package store

import (
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strings"
	"testing"
)

// searchQueries are the queries of search.go by name.
var searchQueries = map[string]string{
	"searchFactsByVectorSQL":    searchFactsByVectorSQL,
	"searchFactsFTSSQL":         searchFactsFTSSQL,
	"searchEpisodesByVectorSQL": searchEpisodesByVectorSQL,
	"searchEpisodesFTSSQL":      searchEpisodesFTSSQL,
}

// TestSearch_EveryQueryFiltersTheSubject reads search.go: every constant
// whose name ends in SQL must be in searchQueries, and every query must
// filter by the tenant and the subject, so that a new search cannot leave
// out the filter unnoticed.
func TestSearch_EveryQueryFiltersTheSubject(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "search.go", nil, 0)
	if err != nil {
		t.Fatalf("parse search.go: %v", err)
	}
	declared := 0
	ast.Inspect(file, func(n ast.Node) bool {
		if lit, ok := n.(*ast.BasicLit); ok && strings.Contains(lit.Value, "FROM ") {
			t.Errorf("search.go has a query outside a constant named ...SQL: %s", lit.Value)
		}
		spec, ok := n.(*ast.ValueSpec)
		if !ok {
			return true
		}
		for _, name := range spec.Names {
			if strings.HasSuffix(name.Name, "SQL") {
				declared++
				if _, ok := searchQueries[name.Name]; !ok {
					t.Errorf("search.go declares %s, which searchQueries does not check", name.Name)
				}
			}
		}
		// The literals of the SQL constants are checked through their values.
		return !slices.ContainsFunc(spec.Names, func(id *ast.Ident) bool { return strings.HasSuffix(id.Name, "SQL") })
	})
	if declared != len(searchQueries) {
		t.Errorf("search.go declares %d queries, searchQueries has %d", declared, len(searchQueries))
	}
	for name, sql := range searchQueries {
		if !strings.Contains(sql, "\nWHERE tenant_id = $1 AND subject_id = $2 AND ") {
			t.Errorf("%s does not filter by tenant_id = $1 and subject_id = $2:\n%s", name, sql)
		}
	}
}
