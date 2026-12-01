package asset

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"asset-platform/internal/iam"
)

type fakeAuthorizer struct {
	context iam.AuthorizationContext
	err     error
	actions []string
}

func (a *fakeAuthorizer) Authorize(_ context.Context, _ string, action string) (iam.AuthorizationContext, error) {
	a.actions = append(a.actions, action)
	return a.context, a.err
}

type fakeRepository struct {
	records       map[string]Record
	lastFilter    ListFilter
	createdFields map[string]any
}

func newFakeRepository() *fakeRepository {
	return &fakeRepository{records: make(map[string]Record)}
}

func (r *fakeRepository) List(_ context.Context, _ string, filter ListFilter) ([]Record, error) {
	r.lastFilter = filter
	var result []Record
	for _, record := range r.records {
		result = append(result, record)
	}
	return result, nil
}

func (r *fakeRepository) Get(_ context.Context, _, id string, _ bool) (Record, error) {
	record, ok := r.records[id]
	if !ok {
		return Record{}, ErrNotFound
	}
	return record, nil
}

func (r *fakeRepository) Create(
	_ context.Context, assetType, ownerID, departmentID, _ string, fields map[string]any,
) (Record, error) {
	r.createdFields = fields
	record := Record{
		ID: "asset-1", Type: assetType, OwnerID: ownerID, DepartmentID: departmentID,
		Version: 1, Fields: fields, CreatedAt: time.Now(), UpdatedAt: time.Now(),
	}
	r.records[record.ID] = record
	return record, nil
}

func (r *fakeRepository) Update(
	_ context.Context, assetType, id string, version int64, _ string, fields map[string]any,
) (Record, error) {
	record, ok := r.records[id]
	if !ok {
		return Record{}, ErrNotFound
	}
	if record.Version != version {
		return Record{}, ErrConflict
	}
	for name, value := range fields {
		record.Fields[name] = value
	}
	record.Version++
	record.Type = assetType
	r.records[id] = record
	return record, nil
}

func (r *fakeRepository) SoftDelete(_ context.Context, _, id string, version int64, _ string) (Record, error) {
	record, ok := r.records[id]
	if !ok {
		return Record{}, ErrNotFound
	}
	if record.Version != version {
		return Record{}, ErrConflict
	}
	now := time.Now()
	record.DeletedAt = &now
	record.Version++
	r.records[id] = record
	return record, nil
}

func (r *fakeRepository) Restore(_ context.Context, _, id string, version int64, _ string) (Record, error) {
	record, ok := r.records[id]
	if !ok || record.Version != version {
		return Record{}, ErrConflict
	}
	record.DeletedAt = nil
	record.Version++
	r.records[id] = record
	return record, nil
}

func (r *fakeRepository) ListVersions(context.Context, string, string) ([]Version, error) {
	return []Version{{Version: 1, Action: "create"}}, nil
}

func (r *fakeRepository) Close() {}

func TestCreateUsesIdentityAndSchemaValidation(t *testing.T) {
	repository := newFakeRepository()
	authorizer := &fakeAuthorizer{context: iam.AuthorizationContext{Principal: iam.Principal{
		UserID: "reporter-1", DepartmentID: "dept-1",
		Roles: []iam.Role{iam.RoleReporter}, DataScope: iam.ScopeOwn,
	}}}
	service := NewService(repository, authorizer)
	record, err := service.Create(t.Context(), "Bearer token", "responsible-department", "", map[string]any{
		"department_name": "信息中心",
	})
	if err != nil {
		t.Fatal(err)
	}
	if record.OwnerID != "reporter-1" || record.DepartmentID != "dept-1" ||
		repository.createdFields["department_name"] != "信息中心" {
		t.Fatalf("identity was not applied server-side: %+v", record)
	}
	if _, err := service.Create(t.Context(), "Bearer token", "responsible-department", "", map[string]any{
		"department_name": "信息中心", "owner_id": "attacker",
	}); !errors.Is(err, ErrValidation) {
		t.Fatalf("system field accepted: %v", err)
	}
}

func TestDataScopeIsAppliedToListAndDetail(t *testing.T) {
	repository := newFakeRepository()
	repository.records["asset-1"] = Record{
		ID: "asset-1", Type: "responsible-department", OwnerID: "other",
		DepartmentID: "dept-child", Version: 1,
		Fields: map[string]any{"department_name": "下属单位"},
	}
	authorizer := &fakeAuthorizer{context: iam.AuthorizationContext{
		Principal: iam.Principal{
			UserID: "reviewer", DepartmentID: "dept-root",
			Roles: []iam.Role{iam.RoleReviewer}, DataScope: iam.ScopeDescendants,
		},
		DepartmentIDs: []string{"dept-root", "dept-child"},
	}}
	service := NewService(repository, authorizer)
	if _, err := service.List(t.Context(), "Bearer token", "responsible-department", ListFilter{}); err != nil {
		t.Fatal(err)
	}
	if len(repository.lastFilter.DepartmentIDs) != 2 || repository.lastFilter.Global {
		t.Fatalf("department scope not applied: %+v", repository.lastFilter)
	}
	if _, err := service.Get(t.Context(), "Bearer token", "responsible-department", "asset-1", false); err != nil {
		t.Fatalf("authorized descendant was hidden: %v", err)
	}
	authorizer.context.DepartmentIDs = []string{"dept-root"}
	if _, err := service.Get(t.Context(), "Bearer token", "responsible-department", "asset-1", false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("out-of-scope asset exposed: %v", err)
	}
}

func TestSensitiveFieldsAreMaskedForNonAuditors(t *testing.T) {
	repository := newFakeRepository()
	repository.records["asset-1"] = Record{
		ID: "asset-1", Type: "responsible-department", OwnerID: "reporter",
		Version: 1, Fields: map[string]any{
			"department_name": "信息中心", "head_phone": "13800000000",
		},
	}
	authorizer := &fakeAuthorizer{context: iam.AuthorizationContext{Principal: iam.Principal{
		UserID: "reporter", Roles: []iam.Role{iam.RoleReporter}, DataScope: iam.ScopeOwn,
	}}}
	service := NewService(repository, authorizer)
	record, err := service.Get(t.Context(), "token", "responsible-department", "asset-1", false)
	if err != nil {
		t.Fatal(err)
	}
	if record.Fields["head_phone"] != "***" {
		t.Fatalf("sensitive value was exposed: %+v", record.Fields)
	}
	authorizer.context.Principal.Roles = []iam.Role{iam.RoleAuditor}
	authorizer.context.Principal.DataScope = iam.ScopeGlobal
	record, err = service.Get(t.Context(), "token", "responsible-department", "asset-1", false)
	if err != nil || record.Fields["head_phone"] != "13800000000" {
		t.Fatalf("auditor could not view complete value: record=%+v err=%v", record, err)
	}
}

func TestOptimisticLockIsPreserved(t *testing.T) {
	repository := newFakeRepository()
	repository.records["asset-1"] = Record{
		ID: "asset-1", Type: "responsible-department", OwnerID: "admin",
		Version: 3, Fields: map[string]any{"department_name": "信息中心"},
	}
	authorizer := &fakeAuthorizer{context: iam.AuthorizationContext{Principal: iam.Principal{
		UserID: "admin", Roles: []iam.Role{iam.RoleAdmin}, DataScope: iam.ScopeGlobal,
	}}}
	service := NewService(repository, authorizer)
	if _, err := service.Update(t.Context(), "token", "responsible-department", "asset-1", 2, map[string]any{
		"department_name": "新名称",
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale update did not conflict: %v", err)
	}
}

type scopedFakeRepository struct {
	*fakeRepository
	getCalls          int
	listVersionsCalls int
	updateCalls       int
	lastVersionFilter ListFilter
	lastUpdateFilter  ListFilter
	versionRows       []Version
}

func (r *scopedFakeRepository) Get(ctx context.Context, assetType, id string, includeDeleted bool) (Record, error) {
	r.getCalls++
	return r.fakeRepository.Get(ctx, assetType, id, includeDeleted)
}

func (r *scopedFakeRepository) ListVersions(ctx context.Context, assetType, id string) ([]Version, error) {
	r.listVersionsCalls++
	return r.fakeRepository.ListVersions(ctx, assetType, id)
}

func (r *scopedFakeRepository) ListAuthorizedVersions(_ context.Context, _ string, id string, filter ListFilter) ([]Version, error) {
	r.lastVersionFilter = filter
	record, ok := r.records[id]
	if !ok || !matchesScope(record, filter) || (!filter.IncludeDeleted && record.DeletedAt != nil) {
		return nil, ErrNotFound
	}
	return r.versionRows, nil
}

func (r *scopedFakeRepository) UpdateAuthorized(
	_ context.Context, assetType, id string, version int64, _ string, filter ListFilter, patch map[string]any,
) (Record, error) {
	r.updateCalls++
	r.lastUpdateFilter = filter
	record, ok := r.records[id]
	if !ok || record.DeletedAt != nil || !matchesScope(record, filter) {
		return Record{}, ErrNotFound
	}
	fields, err := ValidateUpdate(assetType, record.Fields, patch)
	if err != nil {
		return Record{}, err
	}
	return r.fakeRepository.Update(context.Background(), assetType, id, version, "", fields)
}

func TestVersionsAndUpdateUseSingleAcquireScopedPaths(t *testing.T) {
	now := time.Now()
	repo := &scopedFakeRepository{
		fakeRepository: newFakeRepository(),
		versionRows:    []Version{{Version: 2, Action: "update"}, {Version: 1, Action: "create"}},
	}
	repo.records["asset-1"] = Record{
		ID: "asset-1", Type: "responsible-department", OwnerID: "reporter-1",
		DepartmentID: "dept-1", Version: 1, DeletedAt: &now,
		Fields: map[string]any{"department_name": "信息中心", "head_phone": "13800000000"},
	}
	repo.records["asset-2"] = Record{
		ID: "asset-2", Type: "responsible-department", OwnerID: "reporter-1",
		DepartmentID: "dept-1", Version: 1,
		Fields: map[string]any{"department_name": "信息中心", "head_phone": "13800000000"},
	}
	authorizer := &fakeAuthorizer{context: iam.AuthorizationContext{
		Principal: iam.Principal{
			UserID: "reviewer-1", DepartmentID: "dept-root",
			Roles: []iam.Role{iam.RoleReviewer}, DataScope: iam.ScopeDescendants,
		},
		DepartmentIDs: []string{"dept-root", "dept-1"},
	}}
	service := NewService(repo, authorizer)

	// Non-admin must still read versions of an authorized soft-deleted asset in one call.
	versions, err := service.Versions(t.Context(), "token", "responsible-department", "asset-1")
	if err != nil || len(versions) != 2 {
		t.Fatalf("versions=%+v err=%v", versions, err)
	}
	if !repo.lastVersionFilter.IncludeDeleted || repo.getCalls != 0 || repo.listVersionsCalls != 0 {
		t.Fatalf("expected single-call versions without Get/ListVersions fallback: filter=%+v get=%d list=%d",
			repo.lastVersionFilter, repo.getCalls, repo.listVersionsCalls)
	}

	// Single-acquire UpdateAuthorized must preserve masking, validation, and scope checks.
	updated, err := service.Update(t.Context(), "token", "responsible-department", "asset-2", 1, map[string]any{
		"department_code": "D1",
	})
	if err != nil || updated.Version != 2 || updated.Fields["head_phone"] != "***" {
		t.Fatalf("updated=%+v err=%v", updated, err)
	}
	if repo.updateCalls != 1 || repo.getCalls != 0 {
		t.Fatalf("expected UpdateAuthorized without pre-Get: update=%d get=%d", repo.updateCalls, repo.getCalls)
	}

	authorizer.context.DepartmentIDs = []string{"dept-other"}
	if _, err := service.Versions(t.Context(), "token", "responsible-department", "asset-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("out-of-scope versions leaked: %v", err)
	}
	if _, err := service.Update(t.Context(), "token", "responsible-department", "asset-2", 2, map[string]any{"department_code": "D2"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("out-of-scope update leaked: %v", err)
	}
}

func TestIAMAuthorizeTransportPoolSize(t *testing.T) {
	transport := iamAuthorizeTransport()
	if transport.MaxIdleConnsPerHost < 64 || transport.MaxIdleConns < 64 {
		t.Fatalf("unexpectedly small IAM idle pool: %+v", transport)
	}
	if transport.IdleConnTimeout <= 0 || transport.IdleConnTimeout > 5*time.Second {
		t.Fatalf("expected IdleConnTimeout <= 5s below HAProxy keep-alive, got %s", transport.IdleConnTimeout)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

func TestIAMAuthorizerRetriesPreResponseIdleClose(t *testing.T) {
	attempts := 0
	auth := &IAMAuthorizer{
		endpoint: "http://iam.local/api/v1/auth/authorize",
		client: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			attempts++
			if attempts == 1 {
				return nil, io.EOF
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"principal":{"user_id":"u-1"}}`)),
			}, nil
		})},
	}
	ctx, err := auth.Authorize(t.Context(), "Bearer tok", "asset:read")
	if err != nil || ctx.Principal.UserID != "u-1" || attempts != 2 {
		t.Fatalf("expected single EOF retry to succeed: attempts=%d ctx=%+v err=%v", attempts, ctx, err)
	}

	attempts = 0
	auth.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		attempts++
		return &http.Response{StatusCode: http.StatusInternalServerError, Body: io.NopCloser(strings.NewReader(""))}, nil
	})
	if _, err := auth.Authorize(t.Context(), "Bearer tok", "asset:read"); err == nil || attempts != 1 {
		t.Fatalf("must not retry HTTP 500: attempts=%d err=%v", attempts, err)
	}
}
