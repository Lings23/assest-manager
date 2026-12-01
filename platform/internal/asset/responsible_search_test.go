package asset

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"asset-platform/internal/iam"
	"asset-platform/internal/servicekit"
)

func TestBoundedResponsibleSearchAppliesOnlyToDefaultFirstPage(t *testing.T) {
	for _, tc := range []struct {
		name      string
		assetType string
		scope     iam.DataScope
		adjust    func(*ListFilter)
		want      bool
	}{
		{name: "global", scope: iam.ScopeGlobal, want: true},
		{name: "department", scope: iam.ScopeDepartment, want: true},
		{name: "descendant leaf", scope: iam.ScopeDescendants, want: true},
		{name: "descendant subtree", scope: iam.ScopeDescendants, adjust: func(f *ListFilter) { f.DepartmentIDs = []string{"department", "child"} }, want: true},
		{name: "own", scope: iam.ScopeOwn, want: true},
		{name: "scope absent"},
		{name: "department absent", scope: iam.ScopeDepartment, adjust: func(f *ListFilter) { f.DepartmentIDs = nil }},
		{name: "multiple departments", scope: iam.ScopeDepartment, adjust: func(f *ListFilter) { f.DepartmentIDs = []string{"department", "other"} }, want: true},
		{name: "second page", scope: iam.ScopeGlobal, adjust: func(f *ListFilter) { f.Offset = defaultListLimit }},
		{name: "larger page", scope: iam.ScopeGlobal, adjust: func(f *ListFilter) { f.Limit = 100 }, want: true},
		{name: "oversize page", scope: iam.ScopeGlobal, adjust: func(f *ListFilter) { f.Limit = 101 }},
		{name: "explicit sort", scope: iam.ScopeGlobal, adjust: func(f *ListFilter) { f.SortField = "department_name" }},
		{name: "include deleted", scope: iam.ScopeGlobal, adjust: func(f *ListFilter) { f.IncludeDeleted = true }},
		{name: "internal", scope: iam.ScopeGlobal, adjust: func(f *ListFilter) { f.Internal = true }},
		{name: "blank search", scope: iam.ScopeGlobal, adjust: func(f *ListFilter) { f.Search = "  " }},
		{name: "other asset type", assetType: "data", scope: iam.ScopeGlobal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assetType := tc.assetType
			if assetType == "" {
				assetType = "responsible-department"
			}
			filter := ListFilter{Limit: defaultListLimit, Search: "中心", dataScope: tc.scope, Global: tc.scope == iam.ScopeGlobal}
			if tc.scope == iam.ScopeOwn {
				filter.OwnerID = "owner-1"
			}
			if tc.scope == iam.ScopeDepartment || tc.scope == iam.ScopeDescendants {
				filter.DepartmentIDs = []string{"department"}
			}
			if tc.adjust != nil {
				tc.adjust(&filter)
			}
			if got := usesBoundedResponsibleSearch(assetType, filter); got != tc.want {
				t.Fatalf("bounded search = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestSearchPolicyDefaultsAndBulkhead(t *testing.T) {
	t.Setenv("ASSET_SEARCH_MAX_CONNS", "")
	t.Setenv("ASSET_SEARCH_TIMEOUT", "")
	limit, timeout, err := searchPolicyFromEnv(5)
	if err != nil || limit != 2 || timeout != defaultSearchTimeout {
		t.Fatalf("5-conn policy=(%d, %v, %v)", limit, timeout, err)
	}
	if limit10, _, err10 := searchPolicyFromEnv(10); err10 != nil || limit10 != 4 {
		t.Fatalf("10-conn policy=(%d, %v)", limit10, err10)
	}

	t.Setenv("ASSET_SEARCH_MAX_CONNS", "0")
	t.Setenv("ASSET_SEARCH_TIMEOUT", "2s")
	if limit0, timeout0, err0 := searchPolicyFromEnv(5); err0 != nil || limit0 != 0 || timeout0 != 2*time.Second {
		t.Fatalf("explicit override=(%d, %v, %v)", limit0, timeout0, err0)
	}

	t.Setenv("ASSET_SEARCH_MAX_CONNS", "-1")
	if _, _, err := searchPolicyFromEnv(5); err == nil {
		t.Fatal("negative ASSET_SEARCH_MAX_CONNS accepted")
	}
	t.Setenv("ASSET_SEARCH_MAX_CONNS", "1")
	t.Setenv("ASSET_SEARCH_TIMEOUT", "-1s")
	if _, _, err := searchPolicyFromEnv(5); err == nil {
		t.Fatal("negative ASSET_SEARCH_TIMEOUT accepted")
	}
	t.Setenv("ASSET_SEARCH_TIMEOUT", "")

	metrics := servicekit.MetricsFor("asset-search-gate-test")
	store := &Store{metrics: metrics, searchSem: make(chan struct{}, 1)}
	release, err := store.acquireSearchSlot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err := store.acquireSearchSlot(ctx); !errors.Is(err, context.DeadlineExceeded) {
		release()
		t.Fatalf("saturated search slot = %v, want DeadlineExceeded", err)
	}
	release()
	release2, err := store.acquireSearchSlot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	release2()
	if got := searchScopeLabel(ListFilter{DepartmentIDs: []string{"a", "b"}}); got != "descendants" {
		t.Fatalf("scope label = %q, want descendants", got)
	}
	if got := searchScopeLabel(ListFilter{DepartmentIDs: []string{"a"}}); got != "department" {
		t.Fatalf("scope label = %q, want department", got)
	}
	if !strings.Contains(string(iam.ScopeDescendants), "descendants") {
		t.Fatal("unexpected ScopeDescendants constant")
	}
}
