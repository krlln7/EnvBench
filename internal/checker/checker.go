package checker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash"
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
	cmd := exec.CommandContext(ctx, "pg_dump",
		"--schema-only", "--no-owner", "--no-privileges", "--no-comments", dsn)
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("pg_dump: %w", err)
	}
	return string(out), nil
}

// sort lines, remove spacebars, comments
func normalizeSchema(s string) string {
	var lines []string
	for _, l := range strings.Split(s, "\n") {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "--") {
			continue
		}
		if strings.HasPrefix(l, `\restrict`) || strings.HasPrefix(l, `\unrestrict`) {
			continue
		}
		lines = append(lines, l)
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}

func diffLines(a, b string) []string {
	if a == b {
		return nil
	}
	la, lb := strings.Split(a, "\n"), strings.Split(b, "\n")
	var diffs []string
	for i := 0; i < len(la) && i < len(lb) && len(diffs) < 20; i++ {
		if la[i] != lb[i] {
			diffs = append(diffs, fmt.Sprintf("line %d: env=%q ref=%q", i, la[i], lb[i]))
		}
	}
	if len(diffs) == 0 {
		diffs = append(diffs, fmt.Sprintf("length differs: env=%d ref=%d", len(la), len(lb)))
	}
	return diffs
}

// L2

type tableFingerprint struct {
	Rows int64
	Hash string
}

func checkData(ctx context.Context, a, b string) (Level, error) {
	left, err := dataSnapshot(ctx, a)
	if err != nil {
		return Level{}, fmt.Errorf("snapshot environment data: %w", err)
	}
	right, err := dataSnapshot(ctx, b)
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

func dataSnapshot(ctx context.Context, dsn string) (map[string]tableFingerprint, error) {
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
		ORDER BY n.nspname, c.relname`)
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

func checkService(ctx context.Context, a, b string) (Level, error) {
	va, err := serviceSnapshot(ctx, a)
	if err != nil {
		return Level{}, err
	}
	vb, err := serviceSnapshot(ctx, b)
	if err != nil {
		return Level{}, err
	}
	ja, _ := json.Marshal(va)
	jb, _ := json.Marshal(vb)
	if string(ja) == string(jb) {
		return Level{Status: "ok"}, nil
	}
	return Level{Status: "diff", Diffs: []string{
		fmt.Sprintf("env=%s", ja),
		fmt.Sprintf("ref=%s", jb),
	}}, nil
}

func serviceSnapshot(ctx context.Context, dsn string) (map[string]any, error) {
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return nil, err
	}
	defer conn.Close(ctx)

	out := map[string]any{}

	// sequences
	rows, err := conn.Query(ctx, `SELECT schemaname, sequencename, increment_by, start_value, last_value FROM pg_sequences ORDER BY schemaname, sequencename`)
	if err != nil {
		return nil, err
	}
	var seqs []map[string]any
	for rows.Next() {
		var schema, name string
		var inc, start int64
		var last *int64
		if err := rows.Scan(&schema, &name, &inc, &start, &last); err != nil {
			return nil, err
		}
		seqs = append(seqs, map[string]any{"schema": schema, "name": name, "inc": inc, "start": start, "last_value": last})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	out["sequences"] = seqs

	// extensions
	rows, err = conn.Query(ctx, `SELECT extname, extversion FROM pg_extension ORDER BY extname`)
	if err != nil {
		return nil, err
	}
	var exts []map[string]any
	for rows.Next() {
		var name, ver string
		if err := rows.Scan(&name, &ver); err != nil {
			return nil, err
		}
		exts = append(exts, map[string]any{"name": name, "version": ver})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	out["extensions"] = exts

	// parameters
	rows, err = conn.Query(ctx, `SELECT name, setting FROM pg_settings
		WHERE name IN ('default_transaction_isolation','timezone','lc_collate','server_version')
		ORDER BY name`)
	if err != nil {
		return nil, err
	}
	params := map[string]string{}
	for rows.Next() {
		var n, v string
		if err := rows.Scan(&n, &v); err != nil {
			return nil, err
		}
		params[n] = v
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	out["settings"] = params

	// table privileges
	rows, err = conn.Query(ctx, `SELECT grantee, table_schema, table_name, privilege_type, is_grantable
		FROM information_schema.table_privileges
		ORDER BY grantee, table_schema, table_name, privilege_type`)
	if err != nil {
		return nil, err
	}
	var grants []map[string]any
	for rows.Next() {
		var grantee, schema, table, privilege string
		var grantable string
		if err := rows.Scan(&grantee, &schema, &table, &privilege, &grantable); err != nil {
			return nil, err
		}
		grants = append(grants, map[string]any{"grantee": grantee, "schema": schema, "table": table, "privilege": privilege, "grantable": grantable})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	out["table_privileges"] = grants

	return out, nil
}
