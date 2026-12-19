package native

import "testing"

func TestMeaningfulTermsPreservesLikeWildcardLiterals(t *testing.T) {
	for _, q := range []string{`100%_literal\escape`, `100%`, `a_b`, `back\slash`} {
		if got := meaningfulTerms(q); got != q {
			t.Fatalf("meaningfulTerms(%q)=%q, want literal query preserved", q, got)
		}
	}
}
