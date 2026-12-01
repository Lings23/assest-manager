package asset

import (
	"context"
	"crypto/rand"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"asset-platform/internal/assetschema"
	"asset-platform/internal/iam"

	"asset-platform/internal/servicekit"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/*.sql
var migrations embed.FS

func Migrate(ctx context.Context, url string) error {
	return servicekit.MigrateSchema(ctx, url, "asset", migrations)
}
func (s *Store) Ping(ctx context.Context) error { return s.pool.Ping(ctx) }

type Store struct {
	pool          *pgxpool.Pool
	metrics       *servicekit.Metrics
	searchSem     chan struct{}
	searchTimeout time.Duration
}

type ListFilter struct {
	OwnerID        string
	DepartmentIDs  []string
	Global         bool
	IncludeDeleted bool
	Search         string
	SortField      string
	SortDescending bool
	Limit          int
	Offset         int
	Internal       bool
	dataScope      iam.DataScope
}

const (
	defaultListLimit     = 20
	defaultSearchTimeout = 5 * time.Second
)

type Version struct {
	Version   int64           `json:"version"`
	Action    string          `json:"action"`
	ChangedBy string          `json:"changed_by"`
	Snapshot  json.RawMessage `json:"snapshot"`
	CreatedAt time.Time       `json:"created_at"`
}

func defaultSearchConcurrency(maxPoolConns int32) int {
	if maxPoolConns <= 1 {
		return 1
	}
	limit := int(maxPoolConns) * 2 / 5
	if limit < 1 {
		return 1
	}
	return limit
}

func searchPolicyFromEnv(maxPoolConns int32) (int, time.Duration, error) {
	maxConcurrent := defaultSearchConcurrency(maxPoolConns)
	if raw := strings.TrimSpace(os.Getenv("ASSET_SEARCH_MAX_CONNS")); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || value < 0 || value > 100 {
			return 0, 0, fmt.Errorf("ASSET_SEARCH_MAX_CONNS must be between 0 and 100")
		}
		maxConcurrent = value
	}
	timeout := defaultSearchTimeout
	if raw := strings.TrimSpace(os.Getenv("ASSET_SEARCH_TIMEOUT")); raw != "" {
		parsed, err := time.ParseDuration(raw)
		if err != nil || parsed < 0 || parsed > 10*time.Minute {
			return 0, 0, fmt.Errorf("ASSET_SEARCH_TIMEOUT must be between 0 and 10m")
		}
		timeout = parsed
	}
	return maxConcurrent, timeout, nil
}

func OpenStore(ctx context.Context, databaseURL string, observation ...*servicekit.Metrics) (*Store, error) {
	config, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, fmt.Errorf("parse DATABASE_URL: %w", err)
	}
	if err := servicekit.ConfigurePool(config, 10); err != nil {
		return nil, err
	}
	searchLimit, searchTimeout, err := searchPolicyFromEnv(config.MaxConns)
	if err != nil {
		return nil, err
	}
	var metrics *servicekit.Metrics
	if len(observation) > 0 {
		metrics = observation[0]
	}
	if metrics != nil {
		config.ConnConfig.Tracer = servicekit.NewDatabaseTracer(metrics, "primary")
	}
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		return nil, fmt.Errorf("open PostgreSQL: %w", err)
	}
	if metrics != nil {
		metrics.RegisterPool("primary", pool)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping PostgreSQL: %w", err)
	}
	if err := servicekit.CheckSchema(ctx, pool, "asset", migrations); err != nil {
		pool.Close()
		return nil, fmt.Errorf("apply asset migration: %w", err)
	}
	var searchSem chan struct{}
	if searchLimit > 0 {
		searchSem = make(chan struct{}, searchLimit)
	}
	return &Store{
		pool:          pool,
		metrics:       metrics,
		searchSem:     searchSem,
		searchTimeout: searchTimeout,
	}, nil
}

func (s *Store) acquireSearchSlot(ctx context.Context) (func(), error) {
	if s.searchSem == nil {
		return func() {}, nil
	}
	if err := ctx.Err(); err != nil {
		s.metrics.ObserveAssetSearchGate(0, false, errors.Is(err, context.DeadlineExceeded))
		return nil, err
	}
	select {
	case s.searchSem <- struct{}{}:
		s.metrics.ObserveAssetSearchGate(0, false, false)
		return func() { <-s.searchSem }, nil
	default:
	}
	started := time.Now()
	select {
	case s.searchSem <- struct{}{}:
		s.metrics.ObserveAssetSearchGate(time.Since(started), true, false)
		return func() { <-s.searchSem }, nil
	case <-ctx.Done():
		err := ctx.Err()
		s.metrics.ObserveAssetSearchGate(time.Since(started), true, errors.Is(err, context.DeadlineExceeded))
		return nil, err
	}
}

func (s *Store) Close() { s.pool.Close() }

func (s *Store) List(ctx context.Context, assetType string, filter ListFilter) ([]Record, error) {
	isSearch := strings.TrimSpace(filter.Search) != ""
	operation := "asset_list"
	if isSearch {
		operation = "asset_search"
	} else if filter.Offset >= 1000 {
		operation = "asset_deep"
	}
	ctx = servicekit.WithDatabaseOperation(ctx, operation)
	schema, ok := assetschema.Types[assetType]
	if !ok {
		return nil, ErrUnknownType
	}
	maxLimit := 100
	if filter.Internal {
		maxLimit = 5000
	}
	if filter.Limit < 1 || filter.Limit > maxLimit {
		filter.Limit = defaultListLimit
	}
	if filter.Offset < 0 {
		filter.Offset = 0
	}
	if !hasAssetScope(filter) {
		return []Record{}, nil
	}
	if isSearch {
		if s.searchTimeout > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, s.searchTimeout)
			defer cancel()
		}
		release, err := s.acquireSearchSlot(ctx)
		if err != nil {
			return nil, err
		}
		defer release()
	}
	where, arguments := assetFilterSQL(schema, filter, 0)
	addArgument := func(value any) string {
		arguments = append(arguments, value)
		return fmt.Sprintf("$%d", len(arguments))
	}
	sortField := "updated_at"
	if filter.SortField != "" {
		for _, field := range schema.Fields {
			if field.Name == filter.SortField && field.Sortable {
				sortField = field.Name
				break
			}
		}
	}
	direction := "ASC"
	if filter.SortDescending || sortField == "updated_at" {
		direction = "DESC"
	}
	limitPlaceholder := addArgument(filter.Limit)
	offsetPlaceholder := addArgument(filter.Offset)
	page := func(where string) string {
		return fmt.Sprintf(`
			SELECT t.id, t.%s AS sort_key
			FROM asset.%s AS t
			WHERE %s
			ORDER BY t.%s %s, t.id ASC
			LIMIT %s OFFSET %s
		`, quoteIdentifier(sortField), quoteIdentifier(schema.Table), where, quoteIdentifier(sortField), direction, limitPlaceholder, offsetPlaceholder)
	}
	// Materialize only page keys before reading/encoding the full business row.
	// Otherwise PostgreSQL can evaluate to_jsonb(t) for every matching row before
	// sorting or discarding OFFSET rows. Both reads share one statement snapshot.
	boundedSearch := usesBoundedResponsibleSearch(assetType, filter)
	var pageCTEs, selectColumns string
	if boundedSearch {
		pageCTEs = boundedResponsibleSearchCTEs(schema, filter, limitPlaceholder, offsetPlaceholder,
			page("(SELECT saturated FROM probe) AND "+where))
		selectColumns = "to_jsonb(t), (SELECT saturated FROM probe)"
	} else {
		pageCTEs = "page AS MATERIALIZED (" + page(where) + ")"
		selectColumns = "to_jsonb(t)"
	}
	query := fmt.Sprintf(`
		WITH %s
		SELECT %s
		FROM page AS p JOIN asset.%s AS t ON t.id = p.id
		ORDER BY p.sort_key %s, p.id ASC
	`, pageCTEs, selectColumns, quoteIdentifier(schema.Table), direction)
	rows, err := s.pool.Query(ctx, query, arguments...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var records []Record
	var saturated bool
	for rows.Next() {
		var value []byte
		if boundedSearch {
			if err := rows.Scan(&value, &saturated); err != nil {
				return nil, err
			}
		} else if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		record, err := decodeRecord(schema, value)
		if err != nil {
			return nil, err
		}
		records = append(records, record)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if boundedSearch {
		s.metrics.ObserveAssetSearchProbe(searchScopeLabel(filter), saturated)
	}
	return records, nil
}

func (s *Store) Get(ctx context.Context, assetType, id string, includeDeleted bool) (Record, error) {
	ctx = servicekit.WithDatabaseOperation(ctx, "asset_detail")
	schema, ok := assetschema.Types[assetType]
	if !ok {
		return Record{}, ErrUnknownType
	}
	return getRecord(ctx, s.pool, schema, id, includeDeleted, false)
}

func (s *Store) Create(
	ctx context.Context, assetType, ownerID, departmentID, changedBy string, fields map[string]any,
) (Record, error) {
	ctx = servicekit.WithDatabaseOperation(ctx, "asset_create")
	schema, ok := assetschema.Types[assetType]
	if !ok {
		return Record{}, ErrUnknownType
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return Record{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	id, err := newUUID()
	if err != nil {
		return Record{}, err
	}
	names := []string{"id", "owner_id", "department_id"}
	values := []any{id, ownerID, emptyToNil(departmentID)}
	for _, field := range schema.Fields {
		if value, exists := fields[field.Name]; exists {
			names = append(names, quoteIdentifier(field.Name))
			values = append(values, value)
		}
	}
	placeholders := make([]string, len(values))
	for index := range placeholders {
		placeholders[index] = fmt.Sprintf("$%d", index+1)
	}
	query := fmt.Sprintf("INSERT INTO asset.%s AS t (%s) VALUES (%s) RETURNING to_jsonb(t)",
		quoteIdentifier(schema.Table), strings.Join(names, ", "), strings.Join(placeholders, ", "))
	var raw []byte
	if err := tx.QueryRow(ctx, query, values...).Scan(&raw); err != nil {
		return Record{}, err
	}
	record, err := decodeRecord(schema, raw)
	if err != nil {
		return Record{}, err
	}
	if err := writeVersion(ctx, tx, record, "create", changedBy); err != nil {
		return Record{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Record{}, err
	}
	return record, nil
}

func (s *Store) Update(
	ctx context.Context, assetType, id string, expectedVersion int64, changedBy string, fields map[string]any,
) (Record, error) {
	ctx = servicekit.WithDatabaseOperation(ctx, "asset_update")
	schema, ok := assetschema.Types[assetType]
	if !ok {
		return Record{}, ErrUnknownType
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return Record{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	current, err := getRecord(ctx, tx, schema, id, false, true)
	if err != nil {
		return Record{}, err
	}
	return updateInTx(ctx, tx, schema, id, expectedVersion, changedBy, current, fields)
}

func (s *Store) UpdateAuthorized(
	ctx context.Context, assetType, id string, expectedVersion int64, changedBy string, filter ListFilter, patch map[string]any,
) (Record, error) {
	ctx = servicekit.WithDatabaseOperation(ctx, "asset_update")
	schema, ok := assetschema.Types[assetType]
	if !ok {
		return Record{}, ErrUnknownType
	}
	if !hasAssetScope(filter) {
		return Record{}, ErrNotFound
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return Record{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	current, err := getRecord(ctx, tx, schema, id, false, true)
	if err != nil {
		return Record{}, err
	}
	if !matchesScope(current, filter) {
		return Record{}, ErrNotFound
	}
	fields, err := ValidateUpdate(assetType, current.Fields, patch)
	if err != nil {
		return Record{}, err
	}
	return updateInTx(ctx, tx, schema, id, expectedVersion, changedBy, current, fields)
}

func updateInTx(
	ctx context.Context, tx pgx.Tx, schema assetschema.Schema, id string, expectedVersion int64, changedBy string, current Record, fields map[string]any,
) (Record, error) {
	if current.Version != expectedVersion {
		return Record{}, ErrConflict
	}
	if len(fields) == 0 {
		return current, nil
	}
	names := make([]string, 0, len(fields))
	for name := range fields {
		names = append(names, name)
	}
	sort.Strings(names)
	sets := make([]string, 0, len(names)+2)
	arguments := make([]any, 0, len(names)+2)
	for _, name := range names {
		arguments = append(arguments, fields[name])
		sets = append(sets, fmt.Sprintf("%s = $%d", quoteIdentifier(name), len(arguments)))
	}
	sets = append(sets, "version = version + 1", "updated_at = now()")
	arguments = append(arguments, id, expectedVersion)
	query := fmt.Sprintf(`
		UPDATE asset.%s AS t SET %s
		WHERE t.id = $%d AND t.version = $%d AND t.deleted_at IS NULL
		RETURNING to_jsonb(t)
	`, quoteIdentifier(schema.Table), strings.Join(sets, ", "), len(arguments)-1, len(arguments))
	var raw []byte
	if err := tx.QueryRow(ctx, query, arguments...).Scan(&raw); errors.Is(err, pgx.ErrNoRows) {
		return Record{}, ErrConflict
	} else if err != nil {
		return Record{}, err
	}
	record, err := decodeRecord(schema, raw)
	if err != nil {
		return Record{}, err
	}
	if err := writeVersion(ctx, tx, record, "update", changedBy); err != nil {
		return Record{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Record{}, err
	}
	return record, nil
}

func (s *Store) SoftDelete(
	ctx context.Context, assetType, id string, expectedVersion int64, changedBy string,
) (Record, error) {
	return s.changeDeletedState(ctx, assetType, id, expectedVersion, changedBy, true)
}

func (s *Store) Restore(
	ctx context.Context, assetType, id string, expectedVersion int64, changedBy string,
) (Record, error) {
	return s.changeDeletedState(ctx, assetType, id, expectedVersion, changedBy, false)
}

func (s *Store) ListVersions(ctx context.Context, assetType, id string) ([]Version, error) {
	ctx = servicekit.WithDatabaseOperation(ctx, "asset_versions")
	if _, ok := assetschema.Types[assetType]; !ok {
		return nil, ErrUnknownType
	}
	rows, err := s.pool.Query(ctx, `
		SELECT version, action, changed_by, snapshot, created_at
		FROM asset.asset_versions
		WHERE asset_type = $1 AND asset_id = $2
		ORDER BY version DESC
	`, assetType, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var versions []Version
	for rows.Next() {
		var version Version
		if err := rows.Scan(&version.Version, &version.Action, &version.ChangedBy, &version.Snapshot, &version.CreatedAt); err != nil {
			return nil, err
		}
		versions = append(versions, version)
	}
	return versions, rows.Err()
}

func (s *Store) ListAuthorizedVersions(ctx context.Context, assetType, id string, filter ListFilter) ([]Version, error) {
	ctx = servicekit.WithDatabaseOperation(ctx, "asset_versions")
	schema, ok := assetschema.Types[assetType]
	if !ok {
		return nil, ErrUnknownType
	}
	if !hasAssetScope(filter) {
		return nil, ErrNotFound
	}
	scopeFilter := filter
	scopeFilter.IncludeDeleted = true
	scopeFilter.Search = ""
	scopeWhere, args := assetFilterSQL(schema, scopeFilter, 1)
	args = append([]any{id}, args...)
	args = append(args, assetType)
	assetTypePlaceholder := fmt.Sprintf("$%d", len(args))
	query := fmt.Sprintf(`
		WITH authorized AS (
			SELECT 1
			FROM asset.%s AS t
			WHERE t.id = $1 AND %s
		)
		SELECT v.version, v.action, v.changed_by, v.snapshot, v.created_at
		FROM authorized
		LEFT JOIN asset.asset_versions AS v
		  ON v.asset_type = %s AND v.asset_id = $1
		ORDER BY v.version DESC
	`, quoteIdentifier(schema.Table), scopeWhere, assetTypePlaceholder)
	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var versions []Version
	found := false
	for rows.Next() {
		found = true
		var versionNumber *int64
		var action, changedBy *string
		var snapshot json.RawMessage
		var createdAt *time.Time
		if err := rows.Scan(&versionNumber, &action, &changedBy, &snapshot, &createdAt); err != nil {
			return nil, err
		}
		if versionNumber == nil || action == nil || changedBy == nil || createdAt == nil {
			continue
		}
		versions = append(versions, Version{
			Version:   *versionNumber,
			Action:    *action,
			ChangedBy: *changedBy,
			Snapshot:  snapshot,
			CreatedAt: *createdAt,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if !found {
		return nil, ErrNotFound
	}
	return versions, nil
}

func (s *Store) changeDeletedState(
	ctx context.Context, assetType, id string, expectedVersion int64, changedBy string, deleted bool,
) (Record, error) {
	ctx = servicekit.WithDatabaseOperation(ctx, "asset_delete")
	schema, ok := assetschema.Types[assetType]
	if !ok {
		return Record{}, ErrUnknownType
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return Record{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	current, err := getRecord(ctx, tx, schema, id, true, true)
	if err != nil {
		return Record{}, err
	}
	if current.Version != expectedVersion || (deleted && current.DeletedAt != nil) || (!deleted && current.DeletedAt == nil) {
		return Record{}, ErrConflict
	}
	deletedExpression := "NULL"
	action := "restore"
	if deleted {
		deletedExpression = "now()"
		action = "delete"
	}
	query := fmt.Sprintf(`
		UPDATE asset.%s AS t
		SET deleted_at = %s, version = version + 1, updated_at = now()
		WHERE t.id = $1 AND t.version = $2
		RETURNING to_jsonb(t)
	`, quoteIdentifier(schema.Table), deletedExpression)
	var raw []byte
	if err := tx.QueryRow(ctx, query, id, expectedVersion).Scan(&raw); errors.Is(err, pgx.ErrNoRows) {
		return Record{}, ErrConflict
	} else if err != nil {
		return Record{}, err
	}
	record, err := decodeRecord(schema, raw)
	if err != nil {
		return Record{}, err
	}
	if err := writeVersion(ctx, tx, record, action, changedBy); err != nil {
		return Record{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Record{}, err
	}
	return record, nil
}

type queryer interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func getRecord(
	ctx context.Context, queryer queryer, schema assetschema.Schema, id string, includeDeleted, lock bool,
) (Record, error) {
	deletedCondition := "AND t.deleted_at IS NULL"
	if includeDeleted {
		deletedCondition = ""
	}
	lockClause := ""
	if lock {
		lockClause = " FOR UPDATE"
	}
	query := fmt.Sprintf(`
		SELECT to_jsonb(t)
		FROM asset.%s AS t
		WHERE t.id = $1 %s%s
	`, quoteIdentifier(schema.Table), deletedCondition, lockClause)
	var value []byte
	if err := queryer.QueryRow(ctx, query, id).Scan(&value); errors.Is(err, pgx.ErrNoRows) {
		return Record{}, ErrNotFound
	} else if err != nil {
		return Record{}, err
	}
	return decodeRecord(schema, value)
}

func decodeRecord(schema assetschema.Schema, value []byte) (Record, error) {
	var raw map[string]any
	if err := json.Unmarshal(value, &raw); err != nil {
		return Record{}, err
	}
	record := Record{
		ID: stringValue(raw["id"]), Type: schema.Type,
		OwnerID: stringValue(raw["owner_id"]), DepartmentID: stringValue(raw["department_id"]),
		Version: int64Value(raw["version"]), Fields: make(map[string]any, len(schema.Fields)),
	}
	var err error
	record.CreatedAt, err = timeValue(raw["created_at"])
	if err != nil {
		return Record{}, err
	}
	record.UpdatedAt, err = timeValue(raw["updated_at"])
	if err != nil {
		return Record{}, err
	}
	if raw["deleted_at"] != nil {
		value, err := timeValue(raw["deleted_at"])
		if err != nil {
			return Record{}, err
		}
		record.DeletedAt = &value
	}
	for _, field := range schema.Fields {
		if fieldValue, exists := raw[field.Name]; exists && fieldValue != nil {
			record.Fields[field.Name] = fieldValue
		}
	}
	return record, nil
}

func writeVersion(ctx context.Context, tx pgx.Tx, record Record, action, changedBy string) error {
	snapshot, err := json.Marshal(record)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO asset.asset_versions (
			asset_type, asset_id, version, action, changed_by, snapshot
		) VALUES ($1, $2, $3, $4, $5, $6)
	`, record.Type, record.ID, record.Version, action, changedBy, snapshot)
	return err
}

func newUUID() (string, error) {
	value := make([]byte, 16)
	if _, err := rand.Read(value); err != nil {
		return "", err
	}
	value[6] = (value[6] & 0x0f) | 0x40
	value[8] = (value[8] & 0x3f) | 0x80
	encoded := hex.EncodeToString(value)
	return encoded[0:8] + "-" + encoded[8:12] + "-" + encoded[12:16] + "-" + encoded[16:20] + "-" + encoded[20:32], nil
}

func emptyToNil(value string) any {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	return value
}

func quoteIdentifier(value string) string {
	return `"` + strings.ReplaceAll(value, `"`, `""`) + `"`
}

func stringValue(value any) string {
	typed, _ := value.(string)
	return typed
}

func int64Value(value any) int64 {
	number, _ := value.(float64)
	return int64(number)
}

func timeValue(value any) (time.Time, error) {
	typed, ok := value.(string)
	if !ok {
		return time.Time{}, fmt.Errorf("invalid database timestamp")
	}
	return time.Parse(time.RFC3339Nano, typed)
}
