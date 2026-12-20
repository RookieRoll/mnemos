package storage

import (
	"strings"
	"testing"
)

func TestPGSearchPredicatePaths(t *testing.T) {
	if got := pgExpandToken("ab表"); got != "aaabbb表表表" {
		t.Fatalf("expand token=%q", got)
	}
	fields := []string{"o.title", "o.content", "o.tags::text"}

	pred, args := pgSearchPredicate(fields, "o.search_vector", []string{"PostgreSQL", "全文检索"}, "PostgreSQL:* | 全文检索:*", true)
	if strings.Contains(pred, "regexp_replace") || !strings.Contains(pred, "ILIKE") || strings.Contains(pred, "~*") || len(args) != 3 {
		t.Fatalf("long predicate=%q args=%v", pred, args)
	}
	if args[0] != "%PostgreSQL%" || args[1] != "%全文检索%" || args[2] != "PostgreSQL:* | 全文检索:*" {
		t.Fatalf("long args=%v", args)
	}

	wild, wildArgs := pgSearchPredicate(fields, "o.search_vector", []string{`100%_literal\escape`}, "", true)
	if strings.Contains(wild, "regexp_replace") || !strings.Contains(wild, "ILIKE") || len(wildArgs) != 1 || wildArgs[0] != "%"+escapeLike(`100%_literal\escape`)+"%" {
		t.Fatalf("wildcard predicate=%q args=%v", wild, wildArgs)
	}

	short, shortArgs := pgSearchPredicate(fields, "o.search_vector", []string{"go", "并发"}, "go:* | 并发:*", true)
	if !strings.Contains(short, "regexp_replace(") || !strings.Contains(short, "ILIKE") || len(shortArgs) != 3 {
		t.Fatalf("short predicate=%q args=%v", short, shortArgs)
	}
	if shortArgs[0] != "%"+pgExpandToken("go")+"%" || shortArgs[1] != "%"+pgExpandToken("并发")+"%" || shortArgs[2] != "go:* | 并发:*" {
		t.Fatalf("short args=%v", shortArgs)
	}

	mixed, mixedArgs := pgSearchPredicate(fields, "o.search_vector", []string{"SQLite", "并发"}, "SQLite:* | 并发:*", true)
	if !strings.Contains(mixed, "regexp_replace(") || !strings.Contains(mixed, "ILIKE") || len(mixedArgs) != 3 {
		t.Fatalf("mixed predicate=%q args=%v", mixed, mixedArgs)
	}
	if mixedArgs[0] != "%SQLite%" || mixedArgs[1] != "%"+pgExpandToken("并发")+"%" || mixedArgs[2] != "SQLite:* | 并发:*" {
		t.Fatalf("mixed args=%v", mixedArgs)
	}

	off, offArgs := pgSearchPredicate(fields, "o.search_vector", []string{"PostgreSQL", "全文检索"}, "PostgreSQL:* | 全文检索:*", false)
	if !strings.Contains(off, " || ") || !strings.Contains(off, "~*") || strings.Contains(off, "regexp_replace") || len(offArgs) != 2 {
		t.Fatalf("off predicate=%q args=%v", off, offArgs)
	}
}
