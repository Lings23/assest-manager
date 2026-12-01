package asset

import (
	"fmt"
	"strings"

	"asset-platform/internal/assetschema"
	"asset-platform/internal/iam"
)

const (
	responsibleSearchProbeLimit = 512
	maxBoundedSearchPageLimit   = 100
)

func usesBoundedResponsibleSearch(assetType string, filter ListFilter) bool {
	if assetType != "responsible-department" || filter.Internal || filter.IncludeDeleted ||
		filter.Offset != 0 || filter.Limit < 1 || filter.Limit > maxBoundedSearchPageLimit ||
		filter.SortField != "" || strings.TrimSpace(filter.Search) == "" {
		return false
	}
	return hasAssetScope(filter)
}

func searchScopeLabel(filter ListFilter) string {
	switch filter.dataScope {
	case iam.ScopeGlobal, iam.ScopeDepartment, iam.ScopeDescendants, iam.ScopeOwn:
		return string(filter.dataScope)
	}
	switch {
	case filter.Global:
		return string(iam.ScopeGlobal)
	case filter.OwnerID != "":
		return string(iam.ScopeOwn)
	case len(filter.DepartmentIDs) == 1:
		return string(iam.ScopeDepartment)
	case len(filter.DepartmentIDs) > 1:
		return string(iam.ScopeDescendants)
	default:
		return "other"
	}
}

func boundedResponsibleSearchCTEs(schema assetschema.Schema, filter ListFilter, limit, offset, fallback string) string {
	filter.Search = ""
	scopeWhere, scopeArgs := assetFilterSQL(schema, filter, 0)
	searchPlaceholder := fmt.Sprintf("$%d", len(scopeArgs)+1)
	var probes, capChecks, completeCandidates []string
	for index, predicate := range assetSearchPredicates(schema, searchPlaceholder) {
		name := fmt.Sprintf("field_%d", index)
		probes = append(probes, fmt.Sprintf(`%s AS MATERIALIZED (
			SELECT t.id, t.updated_at AS sort_key FROM asset.%s AS t
			WHERE %s AND %s LIMIT %d
		)`, name, quoteIdentifier(schema.Table), scopeWhere, predicate, responsibleSearchProbeLimit))
		capChecks = append(capChecks, fmt.Sprintf("WHEN (SELECT count(*) FROM %s) = %d THEN true", name, responsibleSearchProbeLimit))
		completeCandidates = append(completeCandidates,
			fmt.Sprintf("SELECT id, sort_key FROM %s WHERE NOT (SELECT saturated FROM probe)", name))
	}
	// A field that reaches the cap may have more matches. In that case only
	// the original ordered query can provide a complete page. Both branches
	// use the same snapshot and authorization predicates.
	return fmt.Sprintf(`%s,
		probe AS MATERIALIZED (SELECT CASE %s ELSE false END AS saturated),
		narrow AS MATERIALIZED (
			SELECT id, sort_key FROM (%s) AS candidates
			ORDER BY sort_key DESC, id ASC LIMIT %s OFFSET %s
		),
		broad AS MATERIALIZED (%s),
		page AS MATERIALIZED (SELECT * FROM narrow UNION ALL SELECT * FROM broad)
	`, strings.Join(probes, ",\n"), strings.Join(capChecks, " "), strings.Join(completeCandidates, " UNION "), limit, offset, fallback)
}
