package dbdictionary

import (
	"strings"
	"testing"
)

func TestValidateRelationships(t *testing.T) {
	rel := func(fs, ft, fc, ts, tt, tc string) relationship {
		return relationship{From: columnRef{Schema: fs, Table: ft, Column: fc}, To: columnRef{Schema: ts, Table: tt, Column: tc}}
	}
	cases := []struct {
		name string
		rels []relationship
		ok   bool
	}{
		{"valid", []relationship{rel("public", "issues", "user_id", "public", "users", "id")}, true},
		{"bad from column", []relationship{rel("public", "issues", "us er", "public", "users", "id")}, false},
		{"sensitive column", []relationship{rel("public", "issues", "password", "public", "users", "id")}, false},
		{"self relationship", []relationship{rel("public", "issues", "id", "public", "issues", "id")}, false},
		{"duplicate", []relationship{
			rel("public", "issues", "user_id", "public", "users", "id"),
			rel("public", "issues", "user_id", "public", "users", "id"),
		}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := validateRelationships(c.rels)
			if c.ok && err != nil {
				t.Fatalf("expected ok, got %v", err)
			}
			if !c.ok && err == nil {
				t.Fatal("expected error, got nil")
			}
		})
	}
}

func TestAttachRelationshipsFiltersToSelectedTables(t *testing.T) {
	c := &Connector{}
	e := endpoint{Tables: []table{
		{Schema: "public", Name: "issues"},
		{Schema: "public", Name: "users"},
	}}
	rels := []relationship{
		{From: columnRef{Schema: "public", Table: "issues", Column: "user_id"}, To: columnRef{Schema: "public", Table: "users", Column: "id"}},
		{From: columnRef{Schema: "public", Table: "issues", Column: "tag_id"}, To: columnRef{Schema: "public", Table: "tags", Column: "id"}}, // tags not selected
	}
	e = c.attachRelationships(e, rels)
	if len(e.Relationships) != 1 {
		t.Fatalf("expected 1 relationship after filtering, got %d", len(e.Relationships))
	}
	if e.Relationships[0].To.Table != "users" {
		t.Fatalf("expected the issues→users relationship to remain, got %+v", e.Relationships[0])
	}
}

func relationshipSpec(mysql bool) *querySpec {
	return &querySpec{
		mysql:  mysql,
		refs:   map[columnRef]bool{},
		budget: 256,
		endpoint: endpoint{
			Tables: []table{
				{Schema: "public", Name: "issues", Columns: []string{"id", "user_id", "subject"}},
				{Schema: "public", Name: "users", Columns: []string{"id", "name"}},
			},
			Relationships: []relationship{
				{From: columnRef{Schema: "public", Table: "issues", Column: "user_id"}, To: columnRef{Schema: "public", Table: "users", Column: "id"}},
			},
		},
	}
}

func TestPgSelectJoinAlongRelationship(t *testing.T) {
	s := relationshipSpec(false)
	s.setLimit(maxQueryRows + 1)
	if err := s.pgSelect("SELECT issues.id, users.name FROM public.issues JOIN public.users ON issues.user_id = users.id"); err != nil {
		t.Fatalf("pgSelect join: %v", err)
	}
	if !strings.Contains(s.text, " JOIN ") {
		t.Fatalf("missing JOIN in %q", s.text)
	}
	if !strings.Contains(s.text, `"issues"."user_id" = "users"."id"`) {
		t.Fatalf("missing ON clause in %q", s.text)
	}
}

func TestMysqlSelectJoinAlongRelationship(t *testing.T) {
	s := relationshipSpec(true)
	s.setLimit(maxQueryRows + 1)
	if err := s.mysqlSelect("SELECT issues.id, users.name FROM public.issues JOIN public.users ON issues.user_id = users.id"); err != nil {
		t.Fatalf("mysqlSelect join: %v", err)
	}
	if !strings.Contains(s.text, " JOIN ") {
		t.Fatalf("missing JOIN in %q", s.text)
	}
	if !strings.Contains(s.text, "`issues`.`user_id` = `users`.`id`") {
		t.Fatalf("missing ON clause in %q", s.text)
	}
}

func TestPgSelectRejectsUnlistedJoin(t *testing.T) {
	s := relationshipSpec(false)
	s.setLimit(maxQueryRows + 1)
	// issues.subject = users.name is not an approved relationship
	if err := s.pgSelect("SELECT issues.id FROM public.issues JOIN public.users ON issues.subject = users.name"); err == nil {
		t.Fatalf("expected join_not_allowed, got %q", s.text)
	}
}

// TestPgSelectManyToManyViaJunction verifies a many-to-many traversal through a
// junction table: two chained INNER JOINs, each gated on a configured
// relationship. The parser recurses through nested JoinExpr nodes.
func TestPgSelectManyToManyViaJunction(t *testing.T) {
	s := &querySpec{
		mysql:  false,
		refs:   map[columnRef]bool{},
		budget: 256,
		endpoint: endpoint{
			Tables: []table{
				{Schema: "public", Name: "issues", Columns: []string{"id", "subject"}},
				{Schema: "public", Name: "issue_users", Columns: []string{"issue_id", "user_id"}},
				{Schema: "public", Name: "users", Columns: []string{"id", "name"}},
			},
			Relationships: []relationship{
				{From: columnRef{Schema: "public", Table: "issues", Column: "id"}, To: columnRef{Schema: "public", Table: "issue_users", Column: "issue_id"}},
				{From: columnRef{Schema: "public", Table: "issue_users", Column: "user_id"}, To: columnRef{Schema: "public", Table: "users", Column: "id"}},
			},
		},
	}
	s.setLimit(maxQueryRows + 1)
	query := "SELECT users.name FROM public.issues JOIN public.issue_users ON issues.id = issue_users.issue_id JOIN public.users ON issue_users.user_id = users.id"
	if err := s.pgSelect(query); err != nil {
		t.Fatalf("pgSelect many-to-many: %v", err)
	}
	if !strings.Contains(s.text, `"issues"."id" = "issue_users"."issue_id"`) {
		t.Fatalf("missing first ON clause in %q", s.text)
	}
	if !strings.Contains(s.text, `"issue_users"."user_id" = "users"."id"`) {
		t.Fatalf("missing second ON clause in %q", s.text)
	}
	// two joins => two " JOIN " occurrences
	if strings.Count(s.text, " JOIN ") != 2 {
		t.Fatalf("expected 2 JOINs in %q", s.text)
	}
}
