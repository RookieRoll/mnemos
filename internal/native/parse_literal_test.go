package native

import "testing"

func TestMeaningfulTermsPreservesLikeWildcardLiterals(t *testing.T) {
	for _, q := range []string{`100%_literal\escape`, `100%`, `a_b`, `back\slash`} {
		if got := meaningfulTerms(q); got != q {
			t.Fatalf("meaningfulTerms(%q)=%q, want literal query preserved", q, got)
		}
	}
}

func TestMeaningfulTermsFiltersStopWordsPerWord(t *testing.T) {
	cases := map[string]string{
		"how do I configure user_name":                  "configure user_name",
		"how do I open C:\\Users\\alice\\secret.txt?":   `open C:\Users\alice\secret.txt`,
		"how do I find 100%_literal\\escape in docs":    `find 100%_literal\escape docs`,
		"how do I remember a user_name in the profile?": "user_name profile",
		"how do I": "how do I",
	}
	for q, want := range cases {
		if got := meaningfulTerms(q); got != want {
			t.Fatalf("meaningfulTerms(%q)=%q, want %q", q, got, want)
		}
	}
}
