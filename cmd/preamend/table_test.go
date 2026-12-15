package main

import (
	"bytes"
	"testing"
)

func TestTable(t *testing.T) {
	stacks := []string{"aws/prod", "aws/stage",
		"gcp/projects/prod/eu/services/acme-prod", "gcp/projects/prod/us/services/acme-prod", "gcp/projects/stage/eu/services/acme-stage"}
	names := shortNames(stacks)
	for full, want := range map[string]string{stacks[0]: "aws/prod", stacks[2]: "gcp/prod/eu", stacks[3]: "gcp/prod/us", stacks[4]: "gcp/stage/eu"} {
		if names[full] != want {
			t.Errorf("short name of %s = %q, want %q", full, names[full], want)
		}
	}
	// Names that would collide stay full.
	if n := shortNames([]string{"x/prod/a-prod", "x/prod/b-prod"}); n["x/prod/a-prod"] == n["x/prod/b-prod"] {
		t.Errorf("collision: %v", n)
	}

	var b bytes.Buffer
	printTable(&b, []row{
		{chart: "operator", from: "1.4.0", to: "1.9.0", then: stacks[:1], check: "1 default removed"},
		{chart: "argo-cd", from: "10.9.2", to: "10.20.12", first: stacks[4:], then: stacks[:4], check: "2 defaults removed"},
		{chart: "operator", from: "1.4.0", to: "1.9.0", then: stacks[2:3], check: "1 default removed"},
		{chart: "console", from: "0.3.1", to: "0.3.4", check: "-"},
	}, names)
	want := `CHART      NOW      NEW        FIRST          THEN                    CHECK
argo-cd    10.9.2   10.20.12   gcp/stage/eu   4 stacks                2 defaults removed
console    0.3.1    0.3.4      -              unknown                 -
operator   1.4.0    1.9.0      -              aws/prod, gcp/prod/eu   1 default removed
`
	if b.String() != want {
		t.Errorf("got:\n%s\nwant:\n%s", b.String(), want)
	}
}
