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
	normalized string
	terms      [rerankMaxTerms]string
	termCount  int
	startMask  [256]uint8
	asciiStart bool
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
	// Scan Unicode fields directly into fixed storage instead of allocating
	// strings.Fields/terms slices; whitespace and punctuation semantics match
	// strings.Fields + strings.TrimFunc.
	q := rerankQuery{normalized: normalized, asciiStart: true}
	i := 0
	for i < len(normalized) {
		r, size := utf8.DecodeRuneInString(normalized[i:])
		if !unicode.IsSpace(r) {
			break
		}
		i += size
	}
	for i < len(normalized) {
		start := i
		for i < len(normalized) {
			r, size := utf8.DecodeRuneInString(normalized[i:])
			if unicode.IsSpace(r) {
				break
			}
			i += size
		}
		token := strings.TrimFunc(normalized[start:i], trimRerankPunctuation)
		if token != "" {
			duplicate := false
			for j := 0; j < q.termCount; j++ {
				if q.terms[j] == token {
					duplicate = true
					break
				}
			}
			if !duplicate {
				if q.termCount == rerankMaxTerms {
					return rerankQuery{}, false
				}
				q.terms[q.termCount] = token
				q.termCount++
			}
		}
		for i < len(normalized) {
			r, size := utf8.DecodeRuneInString(normalized[i:])
			if !unicode.IsSpace(r) {
				break
			}
			i += size
		}
	}
	if q.termCount == 0 {
		return rerankQuery{}, false
	}
	for i := 0; i < q.termCount; i++ {
		term := q.terms[i]
		if term[0] >= utf8.RuneSelf {
			q.asciiStart = false
		}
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
// writes the lowercase form into dst (no allocation when dst has
// maxRunes*utf8.UTFMax bytes). ASCII and common caseless CJK/kana/Hangul
// blocks take fast paths; other runes use unicode.ToLower, matching
// strings.ToLower's simple case mapping.
func normalizeRerankText(raw string, maxRunes int, dst []byte) ([]byte, bool, bool) {
	if maxRunes == 0 {
		return dst[:0], len(raw) > 0, true
	}
	if maxRunes < 0 {
		maxRunes = len(raw) + 1
	}
	need := maxRunes * utf8.UTFMax
	if len(dst) < need {
		grown := make([]byte, need)
		copy(grown, dst)
		dst = grown
	}
	outLen := 0
	count := 0
	rawLen := len(raw)
	i := 0
	for i < rawLen && count < maxRunes {
		b := raw[i]
		if b < utf8.RuneSelf {
			if b >= 'A' && b <= 'Z' {
				b += 'a' - 'A'
			}
			dst[outLen] = b
			outLen++
			i++
			count++
			continue
		}
		// Fast copy for the common 3-byte caseless CJK/kana/Hangul blocks,
		// verifying continuation bytes so invalid UTF-8 still takes the exact
		// slow path below. Boundary checks keep the accepted set inside the
		// same blocks as the original range conditions.
		if b >= 0xE3 && b <= 0xED && i+2 < rawLen {
			b1, b2 := raw[i+1], raw[i+2]
			if b1&0xC0 == 0x80 && b2&0xC0 == 0x80 {
				fast := false
				switch b {
				case 0xE3:
					fast = b1 >= 0x90 || (b1 >= 0x81 && b1 <= 0x83)
				case 0xE4, 0xE5, 0xE6, 0xE7, 0xE8, 0xEB, 0xEC:
					fast = true
				case 0xE9:
					fast = b1 <= 0xA7
				case 0xEA:
					fast = b1 >= 0xB0
				case 0xED:
					fast = b1 < 0x9E || (b1 == 0x9E && b2 <= 0xAF)
				}
				if fast {
					dst[outLen] = b
					dst[outLen+1] = b1
					dst[outLen+2] = b2
					outLen += 3
					i += 3
					count++
					continue
				}
			}
		}
		r, size := utf8.DecodeRuneInString(raw[i:])
		if size <= 0 {
			return nil, false, false
		}
		if (r >= 0x3400 && r <= 0x9FFF) || (r >= 0x20000 && r <= 0x2FA1F) ||
			(r >= 0x3040 && r <= 0x30FF) || (r >= 0xAC00 && r <= 0xD7AF) {
			switch size {
			case 2:
				dst[outLen] = raw[i]
				dst[outLen+1] = raw[i+1]
			case 3:
				dst[outLen] = raw[i]
				dst[outLen+1] = raw[i+1]
				dst[outLen+2] = raw[i+2]
			case 4:
				dst[outLen] = raw[i]
				dst[outLen+1] = raw[i+1]
				dst[outLen+2] = raw[i+2]
				dst[outLen+3] = raw[i+3]
			default:
				dst[outLen] = raw[i]
			}
			outLen += size
		} else if lower := unicode.ToLower(r); lower != r {
			var encoded [utf8.UTFMax]byte
			n := utf8.EncodeRune(encoded[:], lower)
			for k := 0; k < n; k++ {
				dst[outLen+k] = encoded[k]
			}
			outLen += n
		} else {
			for k := 0; k < size; k++ {
				dst[outLen+k] = raw[i+k]
			}
			outLen += size
		}
		i += size
		count++
	}
	return dst[:outLen], i < rawLen, true
}

// rerankBytesSuffix checks the bytes after the first two already verified by
// the first-byte mask and second-byte guard in scanRerankField.
func rerankBytesSuffix(text []byte, term string) bool {
	for i := 2; i < len(term); i++ {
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
	n := query.termCount
	var last [rerankMaxTerms]int
	var nearest [rerankMaxTerms]int
	for i := 0; i < n; i++ {
		last[i] = -1
		nearest[i] = rerankNoDistance
	}
	remaining := cursor.remaining
	pos := 0
	for byteIdx := 0; byteIdx < len(text); {
		if remaining < 1 {
			cursor.remaining = 0
			return 0, 0, false
		}
		remaining--
		b := text[byteIdx]
		if b < utf8.RuneSelf || !query.asciiStart {
			for candidates := query.startMask[b]; candidates != 0; candidates &= candidates - 1 {
				ti := bits.TrailingZeros8(candidates)
				term := query.terms[ti]
				if len(term) > len(text)-byteIdx {
					continue
				}
				if remaining < 1 {
					cursor.remaining = 0
					return 0, 0, false
				}
				remaining--
				if len(term) > 1 && text[byteIdx+1] != term[1] {
					continue
				}
				if len(term) > 2 {
					need := len(term) - 2
					if remaining < need {
						cursor.remaining = 0
						return 0, 0, false
					}
					remaining -= need
					if !rerankBytesSuffix(text[byteIdx:], term) {
						continue
					}
				}
				mask |= 1 << uint(ti)
				for u := 0; u < n; u++ {
					if u == ti || last[u] < 0 {
						continue
					}
					d := pos - last[u]
					if d < nearest[ti] {
						nearest[ti] = d
					}
					if d < nearest[u] {
						nearest[u] = d
					}
				}
				last[ti] = pos
			}
		}
		if b < utf8.RuneSelf {
			byteIdx++
			pos++
			continue
		}
		size := 2
		switch {
		case b < 0xE0:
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
	cursor.remaining = remaining
	if bits.OnesCount8(mask) <= 1 {
		return mask, 0, true
	}
	for t := 0; t < n; t++ {
		if mask&(1<<t) == 0 {
			continue
		}
		near := nearest[t]
		if near == rerankNoDistance {
			return mask, rerankNoDistance, true
		}
		if near > distance {
			distance = near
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
		exact := !titleTruncated && string(title) == prepared.normalized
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
