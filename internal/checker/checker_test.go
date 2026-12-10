package checker

import (
	"strings"
	"testing"
)

func TestNormalizeSchemaIgnoresOnlyInternalAttributeVersion(t *testing.T) {
	env := `CREATE SCHEMA bench;
CREATE TABLE bench._test (
    id integer NOT NULL,
    name text
);
ALTER TABLE ONLY bench._test ALTER COLUMN id SET (pg_attver=26306672);
ALTER TABLE ONLY bench._test ALTER COLUMN name SET (pg_attver=26306672);
`
	ref := `CREATE SCHEMA bench;
CREATE TABLE bench._test (
    id integer NOT NULL,
    name text
);
`

	if got, want := normalizeSchema(env), normalizeSchema(ref); got != want {
		t.Fatalf("schema with internal pg_attver markers should normalize equally\n got: %s\nwant: %s", got, want)
	}
}

func TestNormalizeSchemaPreservesUserAttributeOptions(t *testing.T) {
	input := `ALTER TABLE ONLY bench._test ALTER COLUMN id SET (pg_attver=26306672, n_distinct=0.5);`
	got := normalizeSchema(input)
	if !strings.Contains(got, "n_distinct=0.5") {
		t.Fatalf("normalization removed a user-defined attribute option: %q", got)
	}
	if strings.Contains(got, "pg_attver") {
		t.Fatalf("normalization retained the internal pg_attver option: %q", got)
	}
}

func TestNormalizeSchemaDoesNotRemoveOtherDDL(t *testing.T) {
	input := `ALTER TABLE ONLY bench._test ALTER COLUMN id SET NOT NULL;`
	if got := normalizeSchema(input); got != input {
		t.Fatalf("normalization unexpectedly changed unrelated DDL: got %q, want %q", got, input)
	}
}

func TestDiffLinesReportsActualExtraStatements(t *testing.T) {
	extra := `ALTER TABLE ONLY bench._test ALTER COLUMN id SET (n_distinct=0.5);`
	env := normalizeSchema("CREATE SCHEMA bench;\n" + extra)
	ref := normalizeSchema("CREATE SCHEMA bench;")

	diffs := diffLines(env, ref)
	if len(diffs) != 1 || diffs[0] != "env-only: "+`"`+extra+`"` {
		t.Fatalf("expected the actual extra statement, got %#v", diffs)
	}
}
