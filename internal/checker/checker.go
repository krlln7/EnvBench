package checker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash"
	"os"
	"os/exec"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
)

type Report struct {
	Verdict string           `json:"verdict"`
	Levels  map[string]Level `json:"levels"`
}

type Level struct {
	Status string   `json:"status"`
	Diffs  []string `json:"diffs,omitempty"`
}

func EqEnv(ctx context.Context, envDSN, referenceDSN string) (Report, error) {
	rep := Report{Verdict: "equivalent", Levels: map[string]Level{}}

	// L1
	l1, err := checkSchema(ctx, envDSN, referenceDSN)
	if err != nil {
		return rep, err
	}
	rep.Levels["L1"] = l1
	if l1.Status != "ok" {
		rep.Verdict = "not_equivalent"
	}

	// L2
	l2, err := checkData(ctx, envDSN, referenceDSN)
	if err != nil {
		return rep, err
	}
	rep.Levels["L2"] = l2
	if l2.Status != "ok" {
		rep.Verdict = "not_equivalent"
	}

	// L3
	l3, err := checkService(ctx, envDSN, referenceDSN)
	if err != nil {
		return rep, err
	}
	rep.Levels["L3"] = l3
	if l3.Status != "ok" {
		rep.Verdict = "not_equivalent"
	}

	return rep, nil
}

// L1

func checkSchema(ctx context.Context, a, b string) (Level, error) {
	da, err := dumpSchema(ctx, a)
	if err != nil {
		return Level{}, err
	}
	db, err := dumpSchema(ctx, b)
	if err != nil {
		return Level{}, err
	}

	na := normalizeSchema(da)
	nb := normalizeSchema(db)

	ha := sha256.Sum256([]byte(na))
	hb := sha256.Sum256([]byte(nb))
	if ha == hb {
		return Level{Status: "ok"}, nil
	}
	return Level{Status: "diff", Diffs: diffLines(na, nb)}, nil
}

func dumpSchema(ctx context.Context, dsn string) (string, error) {
	args := []string{"--schema-only", "--no-owner", "--no-privileges", "--no-comments"}
	var presence strings.Builder
	// When set, compare only the explicitly declared application schemas.
	// Record schema presence separately: an absent schema is a valid part of
	// an empty logical state, but it must differ from a schema that exists.
	// This also avoids pg_dump's error when -n names no existing schema.
	schemas := selectedSchemas()
	if len(schemas) > 0 {
		conn, err := pgx.Connect(ctx, dsn)
		if err != nil {
			return "", err
		}
		rows, err := conn.Query(ctx, `SELECT nspname FROM pg_namespace WHERE nspname = ANY($1::text[])`, schemas)
		if err != nil {
			_ = conn.Close(ctx)
			return "", err
		}
		found := map[string]bool{}
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				rows.Close()
				_ = conn.Close(ctx)
				return "", err
			}
			found[name] = true
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			_ = conn.Close(ctx)
			return "", err
		}
		rows.Close()
		if err := conn.Close(ctx); err != nil {
			return "", err
		}
		var existing []string
		for _, schema := range schemas {
			if found[schema] {
				presence.WriteString("ENVBENCH_SCHEMA_PRESENT:")
				existing = append(existing, schema)
			} else {
				presence.WriteString("ENVBENCH_SCHEMA_ABSENT:")
			}
			presence.WriteString(schema + "\n")
		}
		if len(existing) == 0 {
			return presence.String(), nil
		}
		for _, schema := range existing {
			args = append(args, "--schema", schema)
		}
	}
	args = append(args, dsn)
	cmd := exec.CommandContext(ctx, "pg_dump", args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		detail := strings.TrimSpace(string(out))
		if detail == "" {
			return "", fmt.Errorf("pg_dump: %w", err)
		}
		return "", fmt.Errorf("pg_dump: %w: %s", err, detail)
	}
	return presence.String() + string(out), nil
}

// sort lines, remove spacebars, comments
func normalizeSchema(s string) string {
	var lines []string
	for _, l := range strings.Split(s, "\n") {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "--") {
			continue
		}
		upper := strings.ToUpper(l)
		// These commands describe the dump client's/session's environment,
		// not application schema. They can differ across PostgreSQL hosts.
		if strings.HasPrefix(upper, "SET ") || strings.HasPrefix(l, "SELECT pg_catalog.set_config(") {
			continue
		}
		if strings.HasPrefix(l, `\restrict`) || strings.HasPrefix(l, `\unrestrict`) {
			continue
		}

		// pg_attver is an internal, server-maintained attribute-version marker
		// exposed through pg_attribute.attoptions by some PostgreSQL builds.
		// Its value differs between independent clusters and is not a
		// user-defined schema property. Remove only this option; preserve any
		// real attribute options that share the same SET (...) clause.
		l = stripInternalAttributeOptions(l)
		if l == "" {
			continue
		}
		lines = append(lines, l)
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}

// stripInternalAttributeOptions removes PostgreSQL's internal pg_attver marker
// from pg_dump's ALTER TABLE ... ALTER COLUMN ... SET (...) statements.
// Other attribute options are retained because they can affect planner behavior
// and are part of the logical schema configuration.
func stripInternalAttributeOptions(statement string) string {
	upper := strings.ToUpper(statement)
	if !strings.HasPrefix(upper, "ALTER TABLE ") || !strings.Contains(upper, " ALTER COLUMN ") {
		return statement
	}

	setIndex := strings.Index(upper, " SET ")
	if setIndex < 0 {
		return statement
	}
	openRel := strings.Index(statement[setIndex:], "(")
	if openRel < 0 {
		return statement
	}
	open := setIndex + openRel
	close := strings.LastIndex(statement, ")")
	if close <= open {
		return statement
	}

	options := splitSQLOptionList(statement[open+1 : close])
	kept := make([]string, 0, len(options))
	removed := false
	for _, option := range options {
		name, _, hasValue := strings.Cut(strings.TrimSpace(option), "=")
		if hasValue && strings.EqualFold(strings.TrimSpace(name), "pg_attver") {
			removed = true
			continue
		}
		kept = append(kept, strings.TrimSpace(option))
	}
	if !removed {
		return statement
	}
	if len(kept) == 0 {
		return ""
	}
	return statement[:open+1] + strings.Join(kept, ", ") + statement[close:]
}

// splitSQLOptionList separates a SET (...) option list on commas that are not
// inside SQL string literals, quoted identifiers, or nested parentheses.
func splitSQLOptionList(value string) []string {
	var options []string
	start := 0
	depth := 0
	var quote byte
	for i := 0; i < len(value); i++ {
		c := value[i]
		if quote != 0 {
			if c == quote {
				if i+1 < len(value) && value[i+1] == quote {
					i++
				} else {
					quote = 0
				}
			}
			continue
		}
		switch c {
		case '\'', '"':
			quote = c
		case '(':
			depth++
		case ')':
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				options = append(options, value[start:i])
				start = i + 1
			}
		}
	}
	options = append(options, value[start:])
	return options
}

func diffLines(a, b string) []string {
	if a == b {
		return nil
	}

	// normalizeSchema sorts statements, so report set/multiset differences
	// rather than pairing lines by position. Positional pairing makes one extra
	// line shift every subsequent diagnostic and creates misleading pairs.
	refCounts := map[string]int{}
	for _, line := range strings.Split(b, "\n") {
		if line != "" {
			refCounts[line]++
		}
	}
	var envOnly []string
	for _, line := range strings.Split(a, "\n") {
		if line == "" {
			continue
		}
		if refCounts[line] > 0 {
			refCounts[line]--
		} else {
			envOnly = append(envOnly, line)
		}
	}

	envCounts := map[string]int{}
	for _, line := range strings.Split(a, "\n") {
		if line != "" {
			envCounts[line]++
		}
	}
	var refOnly []string
	for _, line := range strings.Split(b, "\n") {
		if line == "" {
			continue
		}
		if envCounts[line] > 0 {
			envCounts[line]--
		} else {
			refOnly = append(refOnly, line)
		}
	}

	var diffs []string
	for _, line := range envOnly {
		if len(diffs) == 20 {
			break
		}
		diffs = append(diffs, fmt.Sprintf("env-only: %q", line))
	}
	for _, line := range refOnly {
		if len(diffs) == 20 {
			break
		}
		diffs = append(diffs, fmt.Sprintf("ref-only: %q", line))
	}
	return diffs
}

// L2

type tableFingerprint struct {
	Rows int64
	Hash string
}

func selectedSchemas() []string {
	raw := strings.TrimSpace(os.Getenv("ENVBENCH_CHECK_SCHEMAS"))
	if raw == "" {
		return []string{}
	}
	seen := map[string]bool{}
	var schemas []string
	for _, name := range strings.Split(raw, ",") {
		name = strings.TrimSpace(name)
		if name != "" && !seen[name] {
			seen[name] = true
			schemas = append(schemas, name)
		}
	}
	sort.Strings(schemas)
	return schemas
}

func checkData(ctx context.Context, a, b string) (Level, error) {
	schemas := selectedSchemas()
	left, err := dataSnapshot(ctx, a, schemas)
	if err != nil {
		return Level{}, fmt.Errorf("snapshot environment data: %w", err)
	}
	right, err := dataSnapshot(ctx, b, schemas)
	if err != nil {
		return Level{}, fmt.Errorf("snapshot reference data: %w", err)
	}

	allNames := make(map[string]struct{}, len(left)+len(right))
	for name := range left {
		allNames[name] = struct{}{}
	}
	for name := range right {
		allNames[name] = struct{}{}
	}
	names := make([]string, 0, len(allNames))
	for name := range allNames {
		names = append(names, name)
	}
	sort.Strings(names)

	var diffs []string
	for _, name := range names {
		x, xok := left[name]
		y, yok := right[name]
		if !xok || !yok || x.Rows != y.Rows || x.Hash != y.Hash {
			diffs = append(diffs, fmt.Sprintf("table %s: env(rows=%d, hash=%s) ref(rows=%d, hash=%s)", name, x.Rows, x.Hash, y.Rows, y.Hash))
		}
	}
	if len(diffs) == 0 {
		return Level{Status: "ok"}, nil
	}
	return Level{Status: "diff", Diffs: diffs}, nil
}

func dataSnapshot(ctx context.Context, dsn string, schemas []string) (map[string]tableFingerprint, error) {
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return nil, err
	}
	defer conn.Close(ctx)

	rows, err := conn.Query(ctx, `
		SELECT n.nspname, c.relname
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relkind IN ('r', 'p', 'm')
		  AND NOT c.relispartition
		  AND n.nspname <> 'information_schema'
		  AND n.nspname NOT LIKE 'pg_%'
		  AND (cardinality($1::text[]) = 0 OR n.nspname = ANY($1::text[]))
		ORDER BY n.nspname, c.relname`, schemas)
	if err != nil {
		return nil, err
	}
	type tableName struct{ schema, name string }
	var tables []tableName
	for rows.Next() {
		var t tableName
		if err := rows.Scan(&t.schema, &t.name); err != nil {
			rows.Close()
			return nil, err
		}
		tables = append(tables, t)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	out := make(map[string]tableFingerprint, len(tables))
	for _, table := range tables {
		qualified := pgx.Identifier{table.schema, table.name}.Sanitize()
		query := fmt.Sprintf(`SELECT row_json FROM (SELECT to_jsonb(t)::text AS row_json FROM %s AS t) q ORDER BY row_json COLLATE "C"`, qualified)
		dataRows, err := conn.Query(ctx, query)
		if err != nil {
			return nil, fmt.Errorf("read %s.%s: %w", table.schema, table.name, err)
		}
		h := sha256.New()
		var count int64
		for dataRows.Next() {
			var row string
			if err := dataRows.Scan(&row); err != nil {
				dataRows.Close()
				return nil, err
			}
			writeRow(h, row)
			count++
		}
		if err := dataRows.Err(); err != nil {
			dataRows.Close()
			return nil, err
		}
		dataRows.Close()
		out[table.schema+"."+table.name] = tableFingerprint{Rows: count, Hash: hex.EncodeToString(h.Sum(nil))}
	}
	return out, nil
}

func writeRow(h hash.Hash, row string) {
	_, _ = h.Write([]byte(row))
	_, _ = h.Write([]byte{0})
}

// L3

type sequenceFingerprint struct {
	IncrementBy int64  `json:"increment_by"`
	StartValue  int64  `json:"start_value"`
	LastValue   *int64 `json:"last_value"`
}

type serviceFingerprint struct {
	Sequences  map[string]sequenceFingerprint `json:"sequences"`
	Extensions map[string]string              `json:"extensions"`
}

func checkService(ctx context.Context, a, b string) (Level, error) {
	env, err := serviceSnapshot(ctx, a, selectedSchemas())
	if err != nil {
		return Level{}, fmt.Errorf("snapshot environment service values: %w", err)
	}
	ref, err := serviceSnapshot(ctx, b, selectedSchemas())
	if err != nil {
		return Level{}, fmt.Errorf("snapshot reference service values: %w", err)
	}

	var diffs []string
	sequenceNames := map[string]bool{}
	for name := range env.Sequences {
		sequenceNames[name] = true
	}
	for name := range ref.Sequences {
		sequenceNames[name] = true
	}
	orderedNames := make([]string, 0, len(sequenceNames))
	for name := range sequenceNames {
		orderedNames = append(orderedNames, name)
	}
	sort.Strings(orderedNames)
	for _, name := range orderedNames {
		e, eok := env.Sequences[name]
		r, rok := ref.Sequences[name]
		if !eok || !rok || e.IncrementBy != r.IncrementBy || e.StartValue != r.StartValue || !sameInt64(e.LastValue, r.LastValue) {
			diffs = append(diffs, fmt.Sprintf("sequence %s: env=%+v ref=%+v", name, e, r))
		}
	}

	// The reference defines the extensions required by this logical state.
	// Additional provider-installed extensions are capabilities of the target
	// platform, not part of the application state being reproduced.
	extensionNames := make([]string, 0, len(ref.Extensions))
	for name := range ref.Extensions {
		extensionNames = append(extensionNames, name)
	}
	sort.Strings(extensionNames)
	for _, name := range extensionNames {
		version := ref.Extensions[name]
		if envVersion, ok := env.Extensions[name]; !ok || envVersion != version {
			diffs = append(diffs, fmt.Sprintf("required extension %s: env=%q ref=%q", name, env.Extensions[name], version))
		}
	}

	if len(diffs) == 0 {
		return Level{Status: "ok"}, nil
	}
	return Level{Status: "diff", Diffs: diffs}, nil
}

func sameInt64(a, b *int64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func serviceSnapshot(ctx context.Context, dsn string, schemas []string) (serviceFingerprint, error) {
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return serviceFingerprint{}, err
	}
	defer conn.Close(ctx)

	out := serviceFingerprint{
		Sequences:  map[string]sequenceFingerprint{},
		Extensions: map[string]string{},
	}

	rows, err := conn.Query(ctx, `
		SELECT schemaname, sequencename, increment_by, start_value, last_value
		FROM pg_sequences
		WHERE cardinality($1::text[]) = 0 OR schemaname = ANY($1::text[])
		ORDER BY schemaname, sequencename`, schemas)
	if err != nil {
		return serviceFingerprint{}, err
	}
	for rows.Next() {
		var schema, name string
		var increment, start int64
		var last *int64
		if err := rows.Scan(&schema, &name, &increment, &start, &last); err != nil {
			rows.Close()
			return serviceFingerprint{}, err
		}
		out.Sequences[schema+"."+name] = sequenceFingerprint{IncrementBy: increment, StartValue: start, LastValue: last}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return serviceFingerprint{}, err
	}
	rows.Close()

	rows, err = conn.Query(ctx, `SELECT extname, extversion FROM pg_extension ORDER BY extname`)
	if err != nil {
		return serviceFingerprint{}, err
	}
	for rows.Next() {
		var name, version string
		if err := rows.Scan(&name, &version); err != nil {
			rows.Close()
			return serviceFingerprint{}, err
		}
		out.Extensions[name] = version
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return serviceFingerprint{}, err
	}
	rows.Close()
	return out, nil
}
