package memory

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"
	"unicode"
)

// DefaultNearDupWindow is the near-duplicate merge window applied when the
// caller does not configure one. The save path folds a near-duplicate into an
// existing live observation only while that observation was touched inside this
// window; outside it the save inserts and reports the candidate as a hint.
const DefaultNearDupWindow = 24 * time.Hour

// NearDupReason names the save-path rule that folded a save into a survivor.
// It is the provenance record's discriminator, so an audit can tell a
// normalization-level fold from a same-session continuation.
type NearDupReason string

const (
	// NearDupReasonContentHash: the incoming body normalizes identically to a
	// live observation in the same (agent, project) inside the window.
	NearDupReasonContentHash NearDupReason = "content_hash"
	// NearDupReasonSessionTitle: the incoming save carries the same session id
	// and the same non-empty title as a live observation inside the window,
	// with matching numeric tokens. Syntax-bearing content must also match in
	// full; only plain prose may differ beyond normalization. The merged-away
	// body is kept verbatim in the provenance record.
	NearDupReasonSessionTitle NearDupReason = "session_title"
)

// Valid reports whether r is a recognised near-duplicate reason.
func (r NearDupReason) Valid() bool {
	switch r {
	case NearDupReasonContentHash, NearDupReasonSessionTitle:
		return true
	}
	return false
}

// NearDupMerge describes a save that was folded into an existing observation
// instead of inserting a second live row. It mirrors the provenance row that
// the fold wrote: the survivor it landed on, the rule that matched, and the
// incoming body exactly as it arrived, so a caller can report the merge and an
// operator can inspect the original content and restore it manually.
type NearDupMerge struct {
	// SurvivorID is the live observation the save was folded into. The save
	// result carries this observation, never a new row.
	SurvivorID string
	// Reason is the rule that matched.
	Reason NearDupReason
	// IncomingContent is the merged-away body verbatim (never truncated, never
	// re-normalized), as retained in the provenance record.
	IncomingContent string
	// IncomingHash is the incoming save's exact content hash: the legacy
	// content-hash identity, unchanged in meaning by this feature.
	IncomingHash string
	// NormalizedHash is the incoming save's normalized hash, or empty when
	// only removable sentence marks and whitespace remain.
	NormalizedHash string
}

// NormalizeContentForHash returns the form of content used for near-duplicate
// matching. It is deliberately pure and shallow — no stemming, no synonym
// table, no locale rules — because the memory layer makes no inference: the aim
// is "the same sentence typed twice", not semantic matching.
//
// Plain prose permits Unicode simple lowercase, collapsed whitespace and
// removal of a small set of trailing sentence marks. Interior punctuation and
// other symbols are ambiguous without a language parser, so their presence
// selects literal comparison of the whole body, trimming outer whitespace only.
// This preserves grouping, field access, string quoting, case-sensitive names
// and whitespace inside literals, including through the weaker session/title
// rule. Combining marks are never stripped and no NFC pass is applied.
//
// The exact content hash never uses this function; it is a second, derived key.
func NormalizeContentForHash(content string) string {
	literal := strings.TrimSpace(content)
	prose := strings.TrimRightFunc(literal, func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune(".,!?，。！？、；：", r)
	})
	if hasNearDupSyntax(prose) {
		return literal
	}
	var b strings.Builder
	b.Grow(len(prose))
	pendingSpace := false
	for _, r := range prose {
		if unicode.IsSpace(r) {
			pendingSpace = true
			continue
		}
		if pendingSpace && b.Len() > 0 {
			b.WriteByte(' ')
		}
		pendingSpace = false
		b.WriteRune(unicode.ToLower(r))
	}
	return b.String()
}

func hasNearDupSyntax(content string) bool {
	for _, r := range content {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.IsMark(r) && !unicode.IsSpace(r) {
			return true
		}
	}
	return false
}

// NearDupCodeContent returns the complete comparison body when it contains
// syntax, or an empty string for plain prose. The weaker session/title rule
// must compare the whole syntax-bearing body, including unpunctuated operands.
func NearDupCodeContent(content string) string {
	normalized := NormalizeContentForHash(content)
	if hasNearDupSyntax(normalized) {
		return normalized
	}
	return ""
}

// hashNormalized returns the SHA-256 hex digest of NormalizeContentForHash
// (content), or the empty string when only removable sentence marks and
// whitespace remain. Sentence-marks-only bodies ("...", "!!!") normalize to
// the empty string; treating that as "no near-duplicate key" keeps them from
// colliding with each other instead of matching on nothing.
func hashNormalized(content string) string {
	normalized := NormalizeContentForHash(content)
	if normalized == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(normalized))
	return hex.EncodeToString(sum[:])
}

// resolveNearDupWindow maps the configured window to the effective one. An
// unset window selects DefaultNearDupWindow; a pointer to a zero duration is
// the operator's explicit "0s" and disables near-duplicate merging while
// leaving exact-hash dedup in place.
func resolveNearDupWindow(configured *time.Duration) time.Duration {
	if configured == nil {
		return DefaultNearDupWindow
	}
	if *configured <= 0 {
		return 0
	}
	return *configured
}

// PolarityConflict reports whether two near-identical bodies carry an obvious
// natural-language negation or conclusion reversal (for example 启用/禁用,
// 保留/移除, enable/disable, not/no). Near-duplicate folding must keep both
// records for reconciliation instead of silently merging them.
//
// The check is intentionally conservative and deterministic: counts of
// negation markers plus a small bilingual antonym table. A false positive only
// prevents an automatic fold (the safe direction); it never merges distinct
// conclusions.
func PolarityConflict(a, b string) bool {
	na, nb := normalizePolarityText(a), normalizePolarityText(b)
	if na == nb || NormalizeContentForHash(a) == NormalizeContentForHash(b) {
		return false
	}
	if negationCount(na) != negationCount(nb) {
		return true
	}
	for _, pair := range polarityPairs {
		if pairState(na, pair)*pairState(nb, pair) < 0 {
			return true
		}
	}
	// Both bodies carry polarity/negation clues but no single pair decides the
	// direction (equal-count negations, swapped objects, double negation):
	// treat this as an explicit conflict requiring separate records.
	if hasPolarityLexeme(na) && hasPolarityLexeme(nb) {
		return true
	}
	return false
}

// PolarityReviewNeeded is the conservative weak-match guard: after a
// substantive body change, a negation or polarity term on EITHER side keeps
// both records for review. It catches one-sided cases such as 启用缓存 vs
// 停用缓存 or 允许访问 vs 驳回访问 where the counterpart term is not in the
// antonym table.
func PolarityReviewNeeded(a, b string) bool {
	if PolarityConflict(a, b) {
		return true
	}
	na, nb := normalizePolarityText(a), normalizePolarityText(b)
	if na == nb || NormalizeContentForHash(a) == NormalizeContentForHash(b) {
		return false
	}
	return hasPolarityLexeme(na) || hasPolarityLexeme(nb)
}

// PolarityReasonSuffix distinguishes an explicit opposite-conclusion conflict
// from a conservative one-sided preservation notice for advisory hints.
func PolarityReasonSuffix(a, b string) string {
	if !PolarityReviewNeeded(a, b) {
		return ""
	}
	if PolarityConflict(a, b) {
		return "_opposite_polarity"
	}
	return "_conservative_polarity"
}

func hasPolarityLexeme(text string) bool {
	if negationCount(text) > 0 {
		return true
	}
	for _, pair := range polarityPairs {
		if polarityTermPresent(text, pair.pos) || polarityTermPresent(text, pair.neg) {
			return true
		}
	}
	return false
}

type polarityPair struct {
	pos, neg string
}

var polarityPairs = []polarityPair{
	{"启用", "禁用"}, {"启用", "关闭"}, {"开启", "禁用"}, {"开启", "关闭"},
	{"允许", "禁止"}, {"允许", "拒绝"}, {"保留", "移除"}, {"保留", "删除"},
	{"支持", "不支持"}, {"包含", "排除"}, {"包含", "删除"},
	{"增加", "减少"}, {"添加", "删除"}, {"开启", "停止"},
	{"enable", "disable"}, {"enabled", "disabled"}, {"enables", "disables"},
	{"allow", "forbid"}, {"allow", "prohibit"}, {"allow", "deny"}, {"allow", "disallow"},
	{"keep", "remove"}, {"keep", "delete"}, {"retain", "remove"}, {"retain", "delete"},
	{"include", "exclude"}, {"add", "remove"}, {"increase", "decrease"},
	{"true", "false"}, {"valid", "invalid"}, {"support", "unsupported"},
	{"start", "stop"}, {"open", "close"}, {"accept", "reject"},
}

// Chinese negation phrases are matched longest-first so overlapping markers
// ("不要" vs "不") count once per occurrence.
var chineseNegations = []string{
	"不要", "不能", "不可", "不得", "不应", "不该", "不用", "不启用", "不支持", "不允许",
	"不保留", "不包含", "禁止使用", "不可用", "没有", "严禁", "禁止", "避免",
	"禁用", "关闭", "停止", "移除", "删除", "去掉", "拒绝", "放弃", "失败", "无效", "错误", "取消",
	"勿", "别", "未", "没", "无", "非", "不",
}

var englishNegations = map[string]bool{
	"not": true, "no": true, "never": true, "none": true, "without": true,
	"cannot": true, "cant": true, "dont": true, "doesnt": true, "didnt": true,
	"isnt": true, "arent": true, "wont": true, "wouldnt": true, "shouldnt": true,
	"couldnt": true, "mustnt": true, "neither": true, "nor": true,
	"avoid": true, "avoids": true, "disable": true, "disabled": true, "disables": true,
	"forbid": true, "forbidden": true, "prohibit": true, "prohibited": true,
	"disallow": true, "disallowed": true, "exclude": true, "excluded": true,
	"remove": true, "removed": true, "delete": true, "deleted": true,
	"drop": true, "dropped": true, "stop": true, "stopped": true,
	"reject": true, "rejected": true, "deny": true, "denied": true,
	"fail": true, "failed": true, "false": true, "invalid": true, "unsupported": true,
}

func normalizePolarityText(s string) string {
	s = strings.ToLower(s)
	// Fold contractions so apostrophes do not split negation tokens.
	s = strings.NewReplacer("'", "", "’", "", "‘", "").Replace(s)
	return strings.Join(strings.Fields(s), " ")
}

func negationCount(s string) int {
	count := 0
	// Chinese substring phrases, replaced after match to avoid double-counting.
	rest := s
	for _, phrase := range chineseNegations {
		for {
			idx := strings.Index(rest, phrase)
			if idx < 0 {
				break
			}
			count++
			rest = rest[:idx] + " " + rest[idx+len(phrase):]
		}
	}
	// English word tokens.
	var token strings.Builder
	flush := func() {
		if token.Len() == 0 {
			return
		}
		if englishNegations[token.String()] {
			count++
		}
		token.Reset()
	}
	for _, r := range rest {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			token.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()
	return count
}

func pairState(text string, pair polarityPair) int {
	pos, neg := polarityTermPresent(text, pair.pos), polarityTermPresent(text, pair.neg)
	if pos && !neg {
		return 1
	}
	if neg && !pos {
		return -1
	}
	return 0
}

func polarityTermPresent(text, term string) bool {
	if !isASCIIWord(term) {
		return strings.Contains(text, term)
	}
	for _, field := range strings.FieldsFunc(text, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		if field == term {
			return true
		}
	}
	return false
}

func isASCIIWord(s string) bool {
	for _, r := range s {
		if r > unicode.MaxASCII || !(unicode.IsLetter(r) || unicode.IsDigit(r)) {
			return false
		}
	}
	return s != ""
}
