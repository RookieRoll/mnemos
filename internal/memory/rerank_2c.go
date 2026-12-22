package memory

import (
	"bytes"
	"math/bits"
	"strings"
	"unicode"
	"unicode/utf8"
)

// 2C bounded lexical reranker. It only reorders the first min(10,len(kept))
// entries of SearchOutcome's already-authorized result window after the final
// visibility recheck and utility pass, before the final limit truncation.
// It uses Observation.Title and Observation.Content only (never Snippet,
// contradiction warnings, scores, or other result fields), adds no store
// reads, and has no shared mutable state or asynchronous timeout.
const (
	rerankMaxWindow       = 10
	rerankMaxQueryRunes   = 128
	rerankMaxTerms        = 8
	rerankMaxTitleRunes   = 128
	rerankMaxContentRunes = 1024
	rerankMaxTitleBytes   = rerankMaxTitleRunes * utf8.UTFMax
	rerankMaxContentBytes = rerankMaxContentRunes * utf8.UTFMax
	rerankWorkBudget      = 1500000
	rerankNoDistance      = 1 << 30
)

type rerankQuery struct {
	normalized      string
	normalizedBytes []byte
	terms           []string
	startMask       [256]uint8
}

type rerankScore struct {
	exact    bool
	coverage int
	distance int
}

type rerankPlan struct {
	window  int
	perm    [rerankMaxWindow]int
	changed bool
}

type rerankPlanFunc func(query string, results []SearchResult, budget int) (rerankPlan, bool)

type rerankCursor struct {
	remaining int
}

func (c *rerankCursor) spend(n int) bool {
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

func rerankKeptInPlace(query string, kept []SearchResult) {
	applyRerankWindow(query, kept, computeRerankPlan, rerankWorkBudget)
}

// applyRerankWindow computes a complete local permutation before committing
// it. Invalid plans, budget exhaustion, and panics leave the input untouched.
func applyRerankWindow(query string, results []SearchResult, compute rerankPlanFunc, budget int) bool {
	window := len(results)
	if window > rerankMaxWindow {
		window = rerankMaxWindow
	}
	if window < 2 {
		return true
	}
	plan, ok := computeRerankPlanSafe(compute, query, results[:window], budget)
	if !ok || plan.window != window {
		return false
	}
	if !plan.changed {
		return true
	}
	var seen [rerankMaxWindow]bool
	for i := 0; i < window; i++ {
		idx := plan.perm[i]
		if idx < 0 || idx >= window || seen[idx] {
			return false
		}
		seen[idx] = true
	}
	var tmp [rerankMaxWindow]SearchResult
	for i := 0; i < window; i++ {
		tmp[i] = results[plan.perm[i]]
	}
	copy(results[:window], tmp[:window])
	return true
}

func computeRerankPlanSafe(compute rerankPlanFunc, query string, results []SearchResult, budget int) (plan rerankPlan, ok bool) {
	defer func() {
		if recover() != nil {
			plan = rerankPlan{}
			ok = false
		}
	}()
	return compute(query, results, budget)
}

func rerankQueryExceedsRunes(raw string, max int) bool {
	count := 0
	for range raw {
		count++
		if count > max {
			return true
		}
	}
	return false
}

func prepareRerankQuery(raw string) (rerankQuery, bool) {
	if rerankQueryExceedsRunes(raw, rerankMaxQueryRunes) {
		return rerankQuery{}, false
	}
	if !utf8.ValidString(raw) {
		return rerankQuery{}, false
	}
	normalized := strings.ToLower(strings.TrimSpace(raw))
	if normalized == "" {
		return rerankQuery{}, false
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
			return rerankQuery{}, false
		}
		terms = append(terms, token)
	}
	if len(terms) == 0 {
		return rerankQuery{}, false
	}
	q := rerankQuery{normalized: normalized, normalizedBytes: []byte(normalized), terms: terms}
	for i, term := range terms {
		q.startMask[term[0]] |= 1 << uint(i)
	}
	return q, true
}

func trimRerankPunctuation(r rune) bool {
	switch r {
	case ',', '.', ';', ':', '!', '?', '(', ')', '[', ']', '{', '}', '<', '>', '"', '\'',
		'，', '。', '；', '：', '！', '？', '、', '（', '）', '【', '】', '《', '》', '“', '”', '‘', '’':
		return true
	}
	return false
}

// normalizeRerankText applies the Unicode rune cap before normalization and
// writes the lowercase form into dst without allocating. ASCII and common
// caseless CJK/kana/Hangul blocks take fast paths; other runes use
// unicode.ToLower, matching strings.ToLower's simple case mapping.
func normalizeRerankText(raw string, maxRunes int, dst []byte) ([]byte, bool, bool) {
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

func rerankBytesPrefix(text []byte, term string) bool {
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

// scanRerankField makes one bounded pass over normalized bytes at rune
// boundaries. It records term coverage and the closest pairwise distance
// between distinct terms (rune positions) using last-seen positions, without
// allocating.
func scanRerankField(text []byte, query *rerankQuery, cursor *rerankCursor) (mask uint8, distance int, ok bool) {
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
			if len(term) > 1 && !rerankBytesPrefix(text[byteIdx:], term) {
				continue
			}
			mask |= 1 << ti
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

func rerankScoreBetter(a, b rerankScore) bool {
	if a.exact != b.exact {
		return a.exact
	}
	if a.coverage != b.coverage {
		return a.coverage > b.coverage
	}
	return a.distance < b.distance
}

func isRerankConflict(r SearchResult) bool {
	return len(r.ContradictedBy) > 0 || (r.ContradictionFactor > 0 && r.ContradictionFactor < 1)
}

func computeRerankPlan(query string, results []SearchResult, budget int) (rerankPlan, bool) {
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
	prepared, ok := prepareRerankQuery(query)
	if !ok {
		return rerankPlan{}, false
	}
	cursor := rerankCursor{remaining: budget}
	var scores [rerankMaxWindow]rerankScore
	var textBuf [rerankMaxContentBytes]byte
	for i := 0; i < window; i++ {
		result := &results[i]
		title, titleTruncated, titleOK := normalizeRerankText(result.Observation.Title, rerankMaxTitleRunes, textBuf[:rerankMaxTitleBytes])
		if !titleOK {
			return rerankPlan{}, false
		}
		title = bytes.TrimSpace(title)
		exact := !titleTruncated && bytes.Equal(title, prepared.normalizedBytes)
		if exact {
			scores[i] = rerankScore{exact: true}
			continue
		}
		titleMask, titleDistance, titleOK := scanRerankField(title, &prepared, &cursor)
		if !titleOK {
			return rerankPlan{}, false
		}
		content, _, contentOK := normalizeRerankText(result.Observation.Content, rerankMaxContentRunes, textBuf[:])
		if !contentOK {
			return rerankPlan{}, false
		}
		contentMask, contentDistance, contentOK := scanRerankField(content, &prepared, &cursor)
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
		scores[i] = rerankScore{exact: false, coverage: coverage, distance: distance}
	}

	// Conflict items are fixed barriers: non-conflict entries may only reorder
	// within the contiguous segments between them and can never cross.
	segmentStart := 0
	for i := 0; i <= window; i++ {
		if i != window && !isRerankConflict(results[i]) {
			continue
		}
		segmentEnd := i
		for a := segmentStart + 1; a < segmentEnd; a++ {
			key := plan.perm[a]
			b := a - 1
			for b >= segmentStart && rerankScoreBetter(scores[key], scores[plan.perm[b]]) {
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
