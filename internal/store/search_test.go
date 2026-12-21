package store

import (
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strings"
	"testing"
)

// searchQueries are the queries of search.go and graph.go by name.
var searchQueries = map[string]string{
	"matchQueryEntitiesSQL":     matchQueryEntitiesSQL,
	"searchFactsByGraphSQL":     searchFactsByGraphSQL,
	"searchFactsByVectorSQL":    searchFactsByVectorSQL,
	"searchFactsFTSSQL":         searchFactsFTSSQL,
	"searchEpisodesByVectorSQL": searchEpisodesByVectorSQL,
	"searchEpisodesFTSSQL":      searchEpisodesFTSSQL,
}

// TestSearch_EveryQueryFiltersTheSubject reads search.go and graph.go: every constant
// whose name ends in SQL must be in searchQueries, and every query must
// filter by the tenant and the subject, so that a new search cannot leave
// out the filter unnoticed.
func TestSearch_EveryQueryFiltersTheSubject(t *testing.T) {
	declared := 0
	for _, name := range []string{"search.go", "graph.go"} {
		file, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		declared += checkQueryConstants(t, name, file)
	}
	if declared != len(searchQueries) {
		t.Errorf("the files declare %d queries, searchQueries has %d", declared, len(searchQueries))
	}
	for name, sql := range searchQueries {
		if !strings.Contains(sql, "\nWHERE tenant_id = $1 AND subject_id = $2 AND ") {
			t.Errorf("%s does not filter by tenant_id = $1 and subject_id = $2:\n%s", name, sql)
		}
	}
}

// checkQueryConstants fails on a query of file outside a constant named
// ...SQL and on such a constant missing from searchQueries, and returns how
// many it declares.
func checkQueryConstants(t *testing.T, name string, file *ast.File) int {
	t.Helper()
	declared := 0
	ast.Inspect(file, func(n ast.Node) bool {
		if lit, ok := n.(*ast.BasicLit); ok && strings.Contains(lit.Value, "FROM ") {
			t.Errorf("%s has a query outside a constant named ...SQL: %s", name, lit.Value)
		}
		spec, ok := n.(*ast.ValueSpec)
		if !ok {
			return true
		}
		for _, id := range spec.Names {
			if strings.HasSuffix(id.Name, "SQL") {
				declared++
				if _, ok := searchQueries[id.Name]; !ok {
					t.Errorf("%s declares %s, which searchQueries does not check", name, id.Name)
				}
			}
		}
		// The literals of the SQL constants are checked through their values.
		return !slices.ContainsFunc(spec.Names, func(id *ast.Ident) bool { return strings.HasSuffix(id.Name, "SQL") })
	})
	return declared
}
