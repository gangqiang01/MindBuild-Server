package dbdictionary

import (
	"strings"
	"testing"
)

// virtualSpec builds a querySpec for one table carrying JSON virtual fields,
// without needing a live database. pgSelect/mysqlSelect only parse text and
// emit s.text; the DB is touched later in run/collect, so the rewrite can be
// verified purely from parsing.
func virtualSpec(mysql bool) *querySpec {
	s := &querySpec{
		mysql:  mysql,
		refs:   map[columnRef]bool{},
		budget: 256,
		endpoint: endpoint{Tables: []table{{
			Schema:  "public",
			Name:    "issues",
			Columns: []string{"id", "subject"},
			VirtualFields: []VirtualField{
				{Name: "status", Column: "meta", Key: "status", Type: ScalarText},
				{Name: "priority", Column: "meta", Key: "pri", Type: ScalarInt},
			},
		}}},
	}
	s.setLimit(maxQueryRows + 1)
	return s
}

func TestPgSelectRewritesVirtualField(t *testing.T) {
	s := virtualSpec(false)
	if err := s.pgSelect("SELECT status, priority FROM public.issues WHERE status = 'open' ORDER BY priority DESC"); err != nil {
		t.Fatalf("pgSelect: %v", err)
	}
	if !strings.Contains(s.text, `"issues"."meta"->>'status'`) {
		t.Fatalf("missing status virtual expr in %q", s.text)
	}
	if !strings.Contains(s.text, `("issues"."meta"->>'pri')::int`) {
		t.Fatalf("missing priority virtual expr in %q", s.text)
	}
	if !strings.Contains(s.text, "->>'status') = ") {
		t.Fatalf("missing where comparison over virtual expr in %q", s.text)
	}
	// Virtual refs must NOT enter s.refs (they are not checked against the
	// scalar catalog whitelist); only physical refs do.
	for ref := range s.refs {
		if ref.Column == "status" || ref.Column == "priority" {
			t.Fatalf("virtual ref leaked into s.refs: %v", ref)
		}
	}
}

func TestMysqlSelectRewritesVirtualField(t *testing.T) {
	s := virtualSpec(true)
	if err := s.mysqlSelect("SELECT status FROM public.issues WHERE status = 'open'"); err != nil {
		t.Fatalf("mysqlSelect: %v", err)
	}
	if !strings.Contains(s.text, "JSON_EXTRACT(`issues`.`meta`, '$.status')") {
		t.Fatalf("missing mysql virtual expr in %q", s.text)
	}
	if !strings.Contains(s.text, "JSON_UNQUOTE(") {
		t.Fatalf("missing mysql text unquote in %q", s.text)
	}
}

func TestResolveRejectsUnknownVirtualName(t *testing.T) {
	s := virtualSpec(false)
	// Bind the table first by parsing a trivial select, then resolve an
	// unknown name through a full parse that must fail.
	if err := s.pgSelect("SELECT nope FROM public.issues"); err == nil {
		t.Fatalf("expected error for unknown column %q", s.text)
	}
}
