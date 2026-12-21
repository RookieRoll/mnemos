package storage

import (
	"database/sql"
	"strings"
	"time"
)

type driverKind string

const (
	driverSQLite   driverKind = "sqlite"
	driverPostgres driverKind = "postgres"
)

// dbHandle pairs a database/sql pool with the backend dialect used to build
// the few SQL fragments that cannot be shared verbatim between SQLite and
// PostgreSQL. Embedding *sql.DB keeps existing query call sites unchanged.
type dbHandle struct {
	*sql.DB
	kind driverKind
	path string
	trgm bool
}

func (d *dbHandle) isPostgres() bool { return d.kind == driverPostgres }

func (d *dbHandle) normalizeTime(t time.Time) time.Time {
	if d.isPostgres() {
		return t.UTC().Truncate(time.Microsecond)
	}
	return t
}

func (d *dbHandle) forUpdate() string {
	if d.isPostgres() {
		return " FOR UPDATE"
	}
	return ""
}

func (d *dbHandle) forUpdateOf(alias string) string {
	if d.isPostgres() {
		return " FOR UPDATE OF " + alias
	}
	return ""
}

func (d *dbHandle) nullSafeEq(col string) string {
	if d.isPostgres() {
		return col + " IS NOT DISTINCT FROM ?"
	}
	return col + " IS ?"
}

func (d *dbHandle) boolTrue() string {
	if d.isPostgres() {
		return "true"
	}
	return "1"
}

func (d *dbHandle) boolFalse() string {
	if d.isPostgres() {
		return "false"
	}
	return "0"
}

func (d *dbHandle) maxScalar(a, b string) string {
	if d.isPostgres() {
		return "GREATEST(" + a + ", " + b + ")"
	}
	return "MAX(" + a + ", " + b + ")"
}

func (d *dbHandle) unixSecondsExpr() string {
	if d.isPostgres() {
		return "EXTRACT(EPOCH FROM clock_timestamp())::double precision"
	}
	return dbUnixSeconds
}

// insertIgnoreSQL rewrites the SQLite INSERT OR IGNORE statement for the
// selected dialect. Callers pass the complete SQLite statement.
func (d *dbHandle) insertIgnoreSQL(query string) string {
	if !d.isPostgres() {
		return query
	}
	return strings.Replace(query, "INSERT OR IGNORE INTO", "INSERT INTO", 1) + " ON CONFLICT DO NOTHING"
}

func (d *dbHandle) derivedFromElem(alias string) string {
	if d.isPostgres() {
		return "jsonb_array_elements_text(" + alias + ".derived_from) AS je(value)"
	}
	return "json_each(" + alias + ".derived_from) AS je"
}

func (d *dbHandle) tagExistsPredicate(alias string) string {
	prefix := ""
	if alias != "" {
		prefix = alias + "."
	}
	if d.isPostgres() {
		return "EXISTS (SELECT 1 FROM jsonb_array_elements_text(" + prefix + "tags) AS tag(value) WHERE tag.value = ?)"
	}
	return "EXISTS (SELECT 1 FROM json_each(" + prefix + "tags) AS je WHERE je.value = ?)"
}

func (d *dbHandle) skillProjectSubquery(alias string) string {
	prefix := ""
	if alias != "" {
		prefix = alias + "."
	}
	if d.isPostgres() {
		return "(SELECT je.value FROM jsonb_array_elements_text(" + prefix + "tags) WITH ORDINALITY AS je(value, ord) WHERE left(je.value, 8) = 'project:' ORDER BY je.ord LIMIT 1)"
	}
	return "(SELECT je.value FROM json_each(" + prefix + "tags) AS je WHERE substr(je.value, 1, 8) = 'project:' ORDER BY je.key LIMIT 1)"
}

func (d *dbHandle) jsonTaskPath(alias string) string {
	if d.isPostgres() {
		return "(" + alias + ".payload::jsonb)->>'task'"
	}
	return "json_extract(" + alias + ".payload,'$.task')"
}

func (d *dbHandle) boundedSummaryExpr(alias string) string {
	if d.isPostgres() {
		return "left(" + alias + ".summary, 4099)"
	}
	return "substr(CAST(" + alias + ".summary AS BLOB),1,4099)"
}

func (d *dbHandle) evidenceProjectionFor(alias, table string) string {
	if d.isPostgres() {
		return "COALESCE((SELECT jsonb_agg(jsonb_build_object('key', e.evidence_key, 'locator', e.locator, 'relation', e.relation, 'revision', e.revision, 'selector', e.selector, 'fingerprint', e.fingerprint, 'status', e.status, 'checked_at', e.checked_at) ORDER BY e.evidence_key) FROM " + table + " e WHERE e.observation_id = " + alias + ".id), '[]'::jsonb)::text"
	}
	return "COALESCE((SELECT json_group_array(json_object('key', e.evidence_key, 'locator', e.locator, 'relation', e.relation, 'revision', e.revision, 'selector', e.selector, 'fingerprint', e.fingerprint, 'status', e.status, 'checked_at', e.checked_at)) FROM (SELECT * FROM " + table + " ORDER BY evidence_key) e WHERE e.observation_id = " + alias + ".id), '[]')"
}

func (d *dbHandle) evidenceProjection(alias string) string {
	return d.evidenceProjectionFor(alias, "observation_evidence")
}

func (d *dbHandle) personalEvidenceProjection(alias string) string {
	return d.evidenceProjectionFor(alias, "personal_observation_evidence")
}

func (d *dbHandle) selectObsSQL() string {
	return "SELECT " + d.observationProjection("observations") + " FROM observations"
}

func (d *dbHandle) selectPersonalObsSQL() string {
	return "SELECT " + d.personalObservationProjection("po") + " FROM personal_observations po"
}

// observationProjection projects the shared project observation row. Personal
// observations never live in observations; dedicated reads use
// personalObservationProjection.
func (d *dbHandle) observationProjection(alias string) string {
	parts := strings.Split(obsColumns, ",")
	cols := make([]string, 0, len(parts))
	for _, raw := range parts {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		if alias != "" {
			cols = append(cols, alias+"."+name)
		} else {
			cols = append(cols, name)
		}
	}
	return strings.Join(cols, ", ") + ", " + d.evidenceProjection(alias) + ", " + d.verificationProjection(alias)
}

// personalObservationProjection mirrors observationProjection's scan order
// entirely from personal tables: no project/session/verification fields are
// stored, and all sensitive text comes from personal_observations or
// personal_observation_evidence.
func (d *dbHandle) personalObservationProjection(alias string) string {
	prefix := ""
	if alias != "" {
		prefix = alias + "."
	}
	parts := strings.Split(obsColumns, ",")
	cols := make([]string, 0, len(parts))
	for _, raw := range parts {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		expr := prefix + name
		if alias == "" {
			expr = name
		}
		switch name {
		case "session_id", "project":
			expr = "''"
		case "scope":
			expr = "'personal'"
		}
		cols = append(cols, expr)
	}
	return strings.Join(cols, ", ") + ", " + d.personalEvidenceProjection(alias) + ", '' AS verification_projection, 0 AS verification_legacy"
}

// verificationProjection reads the latest append-only verification event and
// the server-recorded legacy marker for an observation without adding stored
// columns to observations. The event fields are packed into one correlated
// JSON lookup so each observation performs one index seek on the revision
// unique index instead of seven equivalent seeks; the decoded fields match
// the previous scalar projection exactly.
func (d *dbHandle) verificationProjection(alias string) string {
	prefix := ""
	if alias != "" {
		prefix = alias + "."
	}
	id := prefix + "id"
	var object string
	if d.isPostgres() {
		object = "json_build_object('decision', v.decision, 'reviewer_id', v.reviewer_id, 'content_hash', v.content_hash, 'revision', v.revision, 'project', v.project, 'author_id', v.author_id, 'trusted', v.trusted)::text"
	} else {
		object = "json_object('decision', v.decision, 'reviewer_id', v.reviewer_id, 'content_hash', v.content_hash, 'revision', v.revision, 'project', v.project, 'author_id', v.author_id, 'trusted', v.trusted)"
	}
	return strings.Join([]string{
		"COALESCE((SELECT " + object + " FROM observation_verifications v WHERE v.observation_id = " + id + " ORDER BY v.revision DESC LIMIT 1), '')",
		"CASE WHEN EXISTS (SELECT 1 FROM observation_verification_legacy b WHERE b.observation_id = " + id + " AND b.project = COALESCE(" + prefix + "project, '') AND b.author_id = " + prefix + "agent_id AND b.content_hash = COALESCE(" + prefix + "content_hash, '')) THEN 1 ELSE 0 END",
	}, ", ")
}
