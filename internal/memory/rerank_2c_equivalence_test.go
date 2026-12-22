package memory

import (
	"bytes"
	"math/bits"
	"reflect"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"
)

// Reference copy of the pre-optimization 2C lexical plan computation. Tests
// compare the production implementation against this fixed reference for
// permutations, fallbacks and exact budget-exhaustion boundaries.

type rerankRefQuery struct {
	normalized      string
	normalizedBytes []byte
	terms           []string
	startMask       [256]uint8
}

type rerankRefCursor struct{ remaining int }

func (c *rerankRefCursor) spend(n int) bool {
	if n <= 0 {
		return true
	}
	if c.remaining < n {
		c.remaining = 0
		return false
	}
	c.remaining -= n
	return true
}

func rerankRefPrepareQuery(raw string) (rerankRefQuery, bool) {
	if rerankQueryExceedsRunes(raw, rerankMaxQueryRunes) {
		return rerankRefQuery{}, false
	}
	if !utf8.ValidString(raw) {
		return rerankRefQuery{}, false
	}
	normalized := strings.ToLower(strings.TrimSpace(raw))
	if normalized == "" {
		return rerankRefQuery{}, false
	}
	fields := strings.Fields(normalized)
	terms := make([]string, 0, min(len(fields), rerankMaxTerms))
	for _, field := range fields {
		token := strings.TrimFunc(field, trimRerankPunctuation)
		if token == "" {
			continue
		}
		duplicate := false
		for _, existing := range terms {
			if existing == token {
				duplicate = true
				break
			}
		}
		if duplicate {
			continue
		}
		if len(terms) == rerankMaxTerms {
			return rerankRefQuery{}, false
		}
		terms = append(terms, token)
	}
	if len(terms) == 0 {
		return rerankRefQuery{}, false
	}
	q := rerankRefQuery{normalized: normalized, normalizedBytes: []byte(normalized), terms: terms}
	for i, term := range terms {
		q.startMask[term[0]] |= 1 << uint(i)
	}
	return q, true
}

func rerankRefNormalizeText(raw string, maxRunes int, dst []byte) ([]byte, bool, bool) {
	out := dst[:0]
	count := 0
	for i := 0; i < len(raw); {
		if count == maxRunes {
			return out, true, true
		}
		b := raw[i]
		if b < utf8.RuneSelf {
			if b >= 'A' && b <= 'Z' {
				b += 'a' - 'A'
			}
			out = append(out, b)
			i++
			count++
			continue
		}
		r, size := utf8.DecodeRuneInString(raw[i:])
		if size <= 0 {
			return nil, false, false
		}
		if (r >= 0x3400 && r <= 0x9FFF) || (r >= 0x20000 && r <= 0x2FA1F) ||
			(r >= 0x3040 && r <= 0x30FF) || (r >= 0xAC00 && r <= 0xD7AF) {
			out = append(out, raw[i:i+size]...)
		} else if lower := unicode.ToLower(r); lower != r {
			var encoded [utf8.UTFMax]byte
			n := utf8.EncodeRune(encoded[:], lower)
			out = append(out, encoded[:n]...)
		} else {
			out = append(out, raw[i:i+size]...)
		}
		i += size
		count++
	}
	return out, false, true
}

func rerankRefBytesPrefix(text []byte, term string) bool {
	if len(term) > len(text) {
		return false
	}
	for i := 0; i < len(term); i++ {
		if text[i] != term[i] {
			return false
		}
	}
	return true
}

// rerankRefScanFieldExact is the literal reference loop.
func rerankRefScanFieldExact(text []byte, query *rerankRefQuery, cursor *rerankRefCursor) (mask uint8, distance int, ok bool) {
	var last [rerankMaxTerms]int
	var pairBest [rerankMaxTerms][rerankMaxTerms]int
	for i := 0; i < rerankMaxTerms; i++ {
		last[i] = -1
		for j := 0; j < rerankMaxTerms; j++ {
			pairBest[i][j] = rerankNoDistance
		}
	}
	pos := 0
	for byteIdx := 0; byteIdx < len(text); {
		if !cursor.spend(1) {
			return 0, 0, false
		}
		for candidates := query.startMask[text[byteIdx]]; candidates != 0; candidates &= candidates - 1 {
			ti := bits.TrailingZeros8(candidates)
			term := query.terms[ti]
			if len(term) > len(text)-byteIdx {
				continue
			}
			if !cursor.spend(1) {
				return 0, 0, false
			}
			if len(term) > 1 && text[byteIdx+1] != term[1] {
				continue
			}
			if len(term) > 2 && !cursor.spend(len(term)-2) {
				return 0, 0, false
			}
			if len(term) > 1 && !rerankRefBytesPrefix(text[byteIdx:], term) {
				continue
			}
			mask |= 1 << uint(ti)
			for u := 0; u < len(query.terms); u++ {
				if u == ti || last[u] < 0 {
					continue
				}
				d := pos - last[u]
				if d < pairBest[ti][u] {
					pairBest[ti][u] = d
					pairBest[u][ti] = d
				}
			}
			last[ti] = pos
		}
		b := text[byteIdx]
		size := 1
		switch {
		case b < 0x80:
		case b < 0xE0:
			size = 2
		case b < 0xF0:
			size = 3
		default:
			size = 4
		}
		if byteIdx+size > len(text) {
			break
		}
		byteIdx += size
		pos++
	}
	if bits.OnesCount8(mask) <= 1 {
		return mask, 0, true
	}
	for t := 0; t < len(query.terms); t++ {
		if mask&(1<<t) == 0 {
			continue
		}
		nearest := rerankNoDistance
		for u := 0; u < len(query.terms); u++ {
			if u == t || mask&(1<<u) == 0 {
				continue
			}
			if pairBest[t][u] < nearest {
				nearest = pairBest[t][u]
			}
		}
		if nearest == rerankNoDistance {
			return mask, rerankNoDistance, true
		}
		if nearest > distance {
			distance = nearest
		}
	}
	return mask, distance, true
}

type rerankRefScore struct {
	exact    bool
	coverage int
	distance int
}

func rerankRefScoreBetter(a, b rerankRefScore) bool {
	if a.exact != b.exact {
		return a.exact
	}
	if a.coverage != b.coverage {
		return a.coverage > b.coverage
	}
	return a.distance < b.distance
}

func rerankRefIsConflict(r SearchResult) bool {
	return len(r.ContradictedBy) > 0 || (r.ContradictionFactor > 0 && r.ContradictionFactor < 1)
}

func rerankRefComputePlan(query string, results []SearchResult, budget int) (rerankPlan, bool) {
	window := len(results)
	if window > rerankMaxWindow {
		window = rerankMaxWindow
	}
	plan := rerankPlan{window: window}
	for i := 0; i < window; i++ {
		plan.perm[i] = i
	}
	if window < 2 || budget <= 0 {
		return rerankPlan{}, false
	}
	prepared, ok := rerankRefPrepareQuery(query)
	if !ok {
		return rerankPlan{}, false
	}
	cursor := rerankRefCursor{remaining: budget}
	var scores [rerankMaxWindow]rerankRefScore
	var textBuf [rerankMaxContentBytes]byte
	for i := 0; i < window; i++ {
		result := &results[i]
		title, titleTruncated, titleOK := rerankRefNormalizeText(result.Observation.Title, rerankMaxTitleRunes, textBuf[:rerankMaxTitleBytes])
		if !titleOK {
			return rerankPlan{}, false
		}
		title = bytes.TrimSpace(title)
		exact := !titleTruncated && bytes.Equal(title, prepared.normalizedBytes)
		if exact {
			scores[i] = rerankRefScore{exact: true}
			continue
		}
		titleMask, titleDistance, titleOK := rerankRefScanFieldExact(title, &prepared, &cursor)
		if !titleOK {
			return rerankPlan{}, false
		}
		content, _, contentOK := rerankRefNormalizeText(result.Observation.Content, rerankMaxContentRunes, textBuf[:])
		if !contentOK {
			return rerankPlan{}, false
		}
		contentMask, contentDistance, contentOK := rerankRefScanFieldExact(content, &prepared, &cursor)
		if !contentOK {
			return rerankPlan{}, false
		}
		union := titleMask | contentMask
		coverage := bits.OnesCount8(union)
		distance := 0
		if coverage > 1 {
			distance = rerankNoDistance
			if titleMask&union == union && titleDistance < distance {
				distance = titleDistance
			}
			if contentMask&union == union && contentDistance < distance {
				distance = contentDistance
			}
		}
		scores[i] = rerankRefScore{exact: false, coverage: coverage, distance: distance}
	}
	segmentStart := 0
	for i := 0; i <= window; i++ {
		if i != window && !rerankRefIsConflict(results[i]) {
			continue
		}
		segmentEnd := i
		for a := segmentStart + 1; a < segmentEnd; a++ {
			key := plan.perm[a]
			b := a - 1
			for b >= segmentStart && rerankRefScoreBetter(scores[key], scores[plan.perm[b]]) {
				plan.perm[b+1] = plan.perm[b]
				b--
			}
			plan.perm[b+1] = key
		}
		segmentStart = i + 1
	}
	for i := 0; i < window; i++ {
		if plan.perm[i] != i {
			plan.changed = true
			break
		}
	}
	return plan, true
}

func rerankRefApplyPlan(results []SearchResult, plan rerankPlan) []SearchResult {
	out := append([]SearchResult(nil), results...)
	if !plan.changed || plan.window == 0 {
		return out
	}
	for i := 0; i < plan.window; i++ {
		out[i] = results[plan.perm[i]]
	}
	return out
}

func rerankRefEquivalent(t *testing.T, label string, query string, results []SearchResult, budget int) {
	t.Helper()
	wantPlan, wantOK := rerankRefComputePlan(query, results, budget)
	gotPlan, gotOK := computeRerankPlan(query, results, budget)
	if wantOK != gotOK || wantPlan != gotPlan {
		t.Fatalf("%s budget=%d plan mismatch: want ok=%v plan=%+v got ok=%v plan=%+v", label, budget, wantOK, wantPlan, gotOK, gotPlan)
	}
	gotResults := append([]SearchResult(nil), results...)
	gotApplied := applyRerankWindow(query, gotResults, computeRerankPlan, budget)
	wantApplied := wantOK
	var wantResults []SearchResult
	if wantOK {
		wantResults = rerankRefApplyPlan(results, wantPlan)
	} else {
		wantResults = results
	}
	if gotApplied != wantApplied || !reflect.DeepEqual(gotResults, wantResults) {
		t.Fatalf("%s budget=%d apply mismatch: want ok=%v results=%v got ok=%v results=%v", label, budget, wantApplied, rrIDs(wantResults), gotApplied, rrIDs(gotResults))
	}
}

func TestRerank2COptimizedEquivalenceCorpusBudgets(t *testing.T) {
	windows := loadRerankDistWindows(t)
	fixedBudgets := []int{0, 1, 2, 3, 5, 10, 20, 50, 100, 250, 500, 1000, 2000, 5000, 10000, 30000, 100000, rerankWorkBudget}
	for wi, w := range windows {
		for _, budget := range fixedBudgets {
			rerankRefEquivalent(t, "corpus", w.query, w.results, budget)
		}
		// Locate the exact first budget where the reference plan succeeds;
		// compare the boundaries around it so budget-fallback semantics stay
		// identical, not merely the successful permutations.
		lo, hi := 1, rerankWorkBudget
		if _, ok := rerankRefComputePlan(w.query, w.results, hi); !ok {
			t.Fatalf("window %d reference did not plan at full budget", wi)
		}
		for lo < hi {
			mid := lo + (hi-lo)/2
			if _, ok := rerankRefComputePlan(w.query, w.results, mid); ok {
				hi = mid
			} else {
				lo = mid + 1
			}
		}
		for _, budget := range []int{lo - 2, lo - 1, lo, lo + 1, lo + 2} {
			if budget < 0 {
				continue
			}
			rerankRefEquivalent(t, "corpus-boundary", w.query, w.results, budget)
		}
	}
}

func TestRerank2COptimizedEquivalenceEdgeCases(t *testing.T) {
	queries := []string{
		"sqlite wal checkpoint",
		"  SQLITE   wal\tcheckpoint  ",
		"foo, bar; baz! (qux)",
		"用户配置 api_key",
		"foo foo bar foo",
		"a b c d e f g h",
		"a b c d e f g h i",
		"qzxv_no_such_term_2c",
		"CAFÉ 用户配置",
		strings.Repeat("q", 128),
		strings.Repeat("q", 129),
		string([]byte{0xff, 'a'}),
	}
	for _, raw := range queries {
		want, wantOK := rerankRefPrepareQuery(raw)
		got, gotOK := prepareRerankQuery(raw)
		if wantOK != gotOK {
			t.Fatalf("query %q ok mismatch want=%v got=%v", raw, wantOK, gotOK)
		}
		if !wantOK {
			continue
		}
		if want.normalized != got.normalized || !reflect.DeepEqual(want.startMask, got.startMask) ||
			!reflect.DeepEqual(want.terms, got.terms[:got.termCount]) || len(want.terms) != got.termCount {
			t.Fatalf("query %q mismatch: want normalized=%q terms=%v mask=%v got normalized=%q terms=%v count=%d mask=%v",
				raw, want.normalized, want.terms, want.startMask, got.normalized, got.terms, got.termCount, got.startMask)
		}
	}

	normalizeCases := []struct {
		name     string
		raw      string
		maxRunes int
	}{
		{"ascii-upper", "CAFÉ 用户配置 API_KEY", rerankMaxTitleRunes},
		{"unicode-other", "CAFÉ İSTANBUL ß ǅ Ω", rerankMaxTitleRunes},
		{"cjk-kana-hangul", "用户配置カタカナ한글 2C", rerankMaxTitleRunes},
		{"invalid-utf8", string([]byte{0xff, 0xfe, 'A', 0xe4, 0xb8, 0xad}), rerankMaxTitleRunes},
		{"truncated-exact-128", strings.Repeat("a", 128) + "b", rerankMaxTitleRunes},
		{"exact-128", strings.Repeat("a", 128), rerankMaxTitleRunes},
		{"long-content-cap", strings.Repeat("长", 1024) + "overflow", rerankMaxContentRunes},
		{"zero-cap-nonempty", "abc", 0},
		{"zero-cap-empty", "", 0},
		{"negative-cap", "abc 用户", -1},
	}
	for _, tc := range normalizeCases {
		var wantBuf, gotBuf [rerankMaxContentBytes]byte
		want, wantTrunc, wantOK := rerankRefNormalizeText(tc.raw, tc.maxRunes, wantBuf[:])
		got, gotTrunc, gotOK := normalizeRerankText(tc.raw, tc.maxRunes, gotBuf[:])
		if wantOK != gotOK || wantTrunc != gotTrunc || !bytes.Equal(want, got) {
			t.Fatalf("normalize %s mismatch: want ok=%v trunc=%v bytes=%x got ok=%v trunc=%v bytes=%x",
				tc.name, wantOK, wantTrunc, want, gotOK, gotTrunc, got)
		}
	}

	edgeWindows := []struct {
		name  string
		query string
		docs  []SearchResult
	}{
		{
			name:  "conflict-barrier",
			query: "alpha beta",
			docs: []SearchResult{
				rrResult("a", "other", "alpha beta", 50),
				rrResult("b", "other", "alpha far away beta", 40),
				rrResult("conflict", "other", "alpha beta", 30),
				rrResult("c", "other", "none", 20),
			},
		},
		{
			name:  "invalid-utf8-and-case",
			query: "café 用户",
			docs: []SearchResult{
				rrResult("x", "CAFÉ", "用户", 10),
				rrResult("y", string([]byte{0xff, 'a'}), "café 用户", 9),
			},
		},
		{
			name:  "truncated-title-not-exact",
			query: strings.Repeat("a", 128) + "b",
			docs: []SearchResult{
				rrResult("long", strings.Repeat("a", 128)+"b", "none", 10),
				rrResult("short", "none", strings.Repeat("a", 128)+"b", 9),
			},
		},
	}
	// Add the conflict marker without mutating existing fixtures.
	edgeWindows[0].docs[2].ContradictedBy = []string{"ref-1"}
	for _, tc := range edgeWindows {
		for _, budget := range []int{0, 1, 2, 5, 10, 20, 50, 100, 500, 2000, 10000, rerankWorkBudget} {
			rerankRefEquivalent(t, "edge:"+tc.name, tc.query, tc.docs, budget)
		}
	}
}
