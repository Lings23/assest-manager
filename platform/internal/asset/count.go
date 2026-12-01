package asset

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"asset-platform/internal/assetschema"
	"asset-platform/internal/servicekit"
)

type Count struct {
	AssetType string `json:"asset_type"`
	Total     int64  `json:"total"`
}

func hasAssetScope(filter ListFilter) bool {
	return filter.Global || filter.OwnerID != "" || len(filter.DepartmentIDs) > 0
}

// assetFilterSQL is shared by List, ExportPage and Count. An empty authorization
// scope always denies access, including when the caller requests deleted rows.
func assetFilterSQL(schema assetschema.Schema, filter ListFilter, offset int) (string, []any) {
	var conditions []string
	var args []any
	add := func(value any) string {
		args = append(args, value)
		return fmt.Sprintf("$%d", offset+len(args))
	}
	if !filter.IncludeDeleted {
		conditions = append(conditions, "t.deleted_at IS NULL")
	}
	if !filter.Global {
		switch {
		case filter.OwnerID != "":
			conditions = append(conditions, "t.owner_id = "+add(filter.OwnerID))
		case len(filter.DepartmentIDs) == 1:
			conditions = append(conditions, "t.department_id = "+add(filter.DepartmentIDs[0]))
		case len(filter.DepartmentIDs) > 1:
			conditions = append(conditions, "t.department_id = ANY("+add(filter.DepartmentIDs)+")")
		default:
			conditions = append(conditions, "FALSE")
		}
	}
	if search := strings.TrimSpace(filter.Search); search != "" {
		placeholder := fmt.Sprintf("$%d", offset+len(args)+1)
		if predicates := assetSearchPredicates(schema, placeholder); len(predicates) > 0 {
			args = append(args, "%"+search+"%")
			conditions = append(conditions, "("+strings.Join(predicates, " OR ")+")")
		}
	}
	if len(conditions) == 0 {
		return "TRUE", args
	}
	return strings.Join(conditions, " AND "), args
}

func assetSearchPredicates(schema assetschema.Schema, placeholder string) []string {
	var predicates []string
	for _, field := range schema.Fields {
		if field.Searchable {
			predicates = append(predicates, fmt.Sprintf("t.%s::text ILIKE %s", quoteIdentifier(field.Name), placeholder))
		}
	}
	return predicates
}

func (s *Store) Count(ctx context.Context, assetType string, filter ListFilter) (int64, error) {
	ctx = servicekit.WithDatabaseOperation(ctx, "asset_count")
	schema, ok := assetschema.Types[assetType]
	if !ok {
		return 0, ErrUnknownType
	}
	where, args := assetFilterSQL(schema, filter, 0)
	var total int64
	err := s.pool.QueryRow(ctx, "SELECT count(*) FROM asset."+quoteIdentifier(schema.Table)+" AS t WHERE "+where, args...).Scan(&total)
	return total, err
}

// Counts uses one HTTP call and one PostgreSQL statement/snapshot for all types.
// No business fields or sensitive values leave the asset service.
func (s *Store) Counts(ctx context.Context, filter ListFilter) ([]Count, error) {
	ctx = servicekit.WithDatabaseOperation(ctx, "asset_count")
	types := make([]string, 0, len(assetschema.Types))
	for name := range assetschema.Types {
		types = append(types, name)
	}
	sort.Strings(types)
	queries := make([]string, 0, len(types))
	var args []any
	for _, name := range types {
		schema := assetschema.Types[name]
		where, parameters := assetFilterSQL(schema, filter, len(args))
		args = append(args, parameters...)
		// Both identifiers and type literals originate exclusively in the schema.
		queries = append(queries, fmt.Sprintf("SELECT '%s'::text AS asset_type, count(*) AS total FROM asset.%s AS t WHERE %s", name, quoteIdentifier(schema.Table), where))
	}
	rows, err := s.pool.Query(ctx, strings.Join(queries, " UNION ALL ")+" ORDER BY asset_type", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := make([]Count, 0, len(types))
	for rows.Next() {
		var count Count
		if err := rows.Scan(&count.AssetType, &count.Total); err != nil {
			return nil, err
		}
		counts = append(counts, count)
	}
	return counts, rows.Err()
}
