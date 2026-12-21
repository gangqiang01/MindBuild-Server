package dbdictionary

import "testing"

func TestValidateVirtualField(t *testing.T) {
	physical := map[string]bool{"id": true, "meta": true, "data": true}
	cases := []struct {
		name string
		f    VirtualField
		ok   bool
	}{
		{"valid text", VirtualField{Name: "status", Column: "meta", Key: "status", Type: ScalarText}, true},
		{"valid int", VirtualField{Name: "priority", Column: "meta", Key: "pri", Type: ScalarInt}, true},
		{"bad name", VirtualField{Name: "1bad", Column: "meta", Key: "k", Type: ScalarText}, false},
		{"sensitive name", VirtualField{Name: "password", Column: "meta", Key: "k", Type: ScalarText}, false},
		{"bad column", VirtualField{Name: "x", Column: "m;eta", Key: "k", Type: ScalarText}, false},
		{"missing source column", VirtualField{Name: "x", Column: "nope", Key: "k", Type: ScalarText}, false},
		{"bad key with quote", VirtualField{Name: "x", Column: "meta", Key: "k'", Type: ScalarText}, false},
		{"bad key with dot", VirtualField{Name: "x", Column: "meta", Key: "a.b", Type: ScalarText}, false},
		{"bad type", VirtualField{Name: "x", Column: "meta", Key: "k", Type: ScalarType("blob")}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := validateVirtualField(c.f, physical)
			if c.ok && err != nil {
				t.Fatalf("expected ok, got %v", err)
			}
			if !c.ok && err == nil {
				t.Fatalf("expected error, got nil")
			}
		})
	}
}

func TestValidateVirtualFieldsCollisions(t *testing.T) {
	physical := map[string]bool{"id": true, "meta": true}
	if err := validateVirtualFields([]VirtualField{
		{Name: "status", Column: "meta", Key: "status", Type: ScalarText},
		{Name: "status", Column: "meta", Key: "other", Type: ScalarText},
	}, physical); err == nil {
		t.Fatal("expected duplicate name error")
	}
	if err := validateVirtualFields([]VirtualField{
		{Name: "id", Column: "meta", Key: "id", Type: ScalarText},
	}, physical); err == nil {
		t.Fatal("expected collision with physical column")
	}
}

func TestVirtualExprPostgres(t *testing.T) {
	s := &querySpec{mysql: false}
	cases := []struct {
		vf   VirtualField
		want string
	}{
		{VirtualField{Name: "status", Column: "meta", Key: "status", Type: ScalarText},
			`("issues"."meta"->>'status')`},
		{VirtualField{Name: "priority", Column: "meta", Key: "pri", Type: ScalarInt},
			`("issues"."meta"->>'pri')::int`},
		{VirtualField{Name: "active", Column: "meta", Key: "on", Type: ScalarBool},
			`("issues"."meta"->>'on')::boolean`},
		{VirtualField{Name: "created", Column: "data", Key: "ts", Type: ScalarTimestamp},
			`("issues"."data"->>'ts')::timestamptz`},
		{VirtualField{Name: "uid", Column: "data", Key: "uuid", Type: ScalarUUID},
			`("issues"."data"->>'uuid')::uuid`},
	}
	for _, c := range cases {
		got := s.virtualExpr("issues", c.vf)
		if got != c.want {
			t.Fatalf("pg %+v: got %q want %q", c.vf, got, c.want)
		}
	}
}

func TestVirtualExprMySQL(t *testing.T) {
	s := &querySpec{mysql: true}
	cases := []struct {
		vf   VirtualField
		want string
	}{
		{VirtualField{Name: "status", Column: "meta", Key: "status", Type: ScalarText},
			"JSON_UNQUOTE(JSON_EXTRACT(`issues`.`meta`, '$.status'))"},
		{VirtualField{Name: "priority", Column: "meta", Key: "pri", Type: ScalarInt},
			"CAST(JSON_EXTRACT(`issues`.`meta`, '$.pri') AS SIGNED)"},
		{VirtualField{Name: "active", Column: "meta", Key: "on", Type: ScalarBool},
			"CAST(JSON_EXTRACT(`issues`.`meta`, '$.on') AS SIGNED)"},
		{VirtualField{Name: "created", Column: "data", Key: "ts", Type: ScalarTimestamp},
			"CAST(JSON_EXTRACT(`issues`.`data`, '$.ts') AS DATETIME)"},
	}
	for _, c := range cases {
		got := s.virtualExpr("issues", c.vf)
		if got != c.want {
			t.Fatalf("mysql %+v: got %q want %q", c.vf, got, c.want)
		}
	}
}
