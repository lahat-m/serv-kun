package pgupgrade

import (
	"strings"
	"testing"
)

// As pg_dumpall 18 writes it for a cluster like mis's: the image's owner, a
// role the app's migrations made for row-level security, and a login role.
const dumpallRoles = `--
-- PostgreSQL database cluster dump
--

\restrict abc123

SET default_transaction_read_only = off;

SET client_encoding = 'UTF8';
SET standard_conforming_strings = on;

--
-- Roles
--

CREATE ROLE mis;
ALTER ROLE mis WITH SUPERUSER INHERIT CREATEROLE CREATEDB LOGIN REPLICATION BYPASSRLS PASSWORD 'SCRAM-SHA-256$4096:aaa';
CREATE ROLE splm_app;
ALTER ROLE splm_app WITH NOSUPERUSER INHERIT NOCREATEROLE NOCREATEDB NOLOGIN NOREPLICATION NOBYPASSRLS;
CREATE ROLE "Report ""ro""";
ALTER ROLE "Report ""ro""" WITH NOSUPERUSER INHERIT NOCREATEROLE NOCREATEDB LOGIN NOREPLICATION NOBYPASSRLS PASSWORD 'SCRAM-SHA-256$4096:bbb';
COMMENT ON ROLE splm_app IS 'row-level security';

--
-- User Configurations
--

--
-- User Config "Report ""ro"""
--

ALTER ROLE "Report ""ro""" SET statement_timeout TO '30s';
ALTER ROLE mis IN DATABASE mis SET work_mem TO '64MB';

--
-- Role memberships
--

GRANT splm_app TO mis WITH INHERIT TRUE GRANTED BY mis;
GRANT pg_read_all_data TO "Report ""ro""" WITH INHERIT TRUE GRANTED BY mis;

\unrestrict abc123

--
-- PostgreSQL database cluster dump complete
--
`

func TestRoleScriptIntoAFreshCluster(t *testing.T) {
	got := RoleScript(dumpallRoles, "mis", map[string]bool{"mis": true, "pg_read_all_data": true})
	for _, gone := range []string{"CREATE ROLE mis;", "ALTER ROLE mis WITH", "SCRAM-SHA-256$4096:aaa",
		"statement_timeout", "work_mem"} {
		if strings.Contains(got, gone) {
			t.Errorf("kept %q:\n%s", gone, got)
		}
	}
	for _, kept := range []string{`\restrict abc123`, "CREATE ROLE splm_app;", "ALTER ROLE splm_app WITH NOSUPERUSER",
		`CREATE ROLE "Report ""ro""";`, "SCRAM-SHA-256$4096:bbb", "COMMENT ON ROLE splm_app",
		"GRANT splm_app TO mis", `GRANT pg_read_all_data TO "Report ""ro"""`, `\unrestrict abc123`} {
		if !strings.Contains(got, kept) {
			t.Errorf("left out %q:\n%s", kept, got)
		}
	}
}

func TestRoleScriptOverAnEarlierLoad(t *testing.T) {
	got := RoleScript(dumpallRoles, "mis", map[string]bool{"mis": true, "splm_app": true, `Report "ro"`: true})
	if strings.Contains(got, "CREATE ROLE") {
		t.Errorf("creates a role that exists:\n%s", got)
	}
	// The attributes are set again: they may have changed since.
	if !strings.Contains(got, "ALTER ROLE splm_app WITH") || !strings.Contains(got, `ALTER ROLE "Report ""ro""" WITH`) {
		t.Errorf("left out the attributes:\n%s", got)
	}
}

func TestRoleStatement(t *testing.T) {
	for _, c := range []struct{ line, prefix, role, rest string }{
		{"CREATE ROLE splm_app;\n", "CREATE ROLE ", "splm_app", ";"},
		{"CREATE ROLE \"A b\";\r\n", "CREATE ROLE ", "A b", ";"},
		{`ALTER ROLE "x""y" WITH LOGIN;`, "ALTER ROLE ", `x"y`, " WITH LOGIN;"},
		{"ALTER ROLE app SET search_path TO a;", "ALTER ROLE ", "app", " SET search_path TO a;"},
	} {
		role, rest, ok := roleStatement(c.line, c.prefix)
		if !ok || role != c.role || rest != c.rest {
			t.Errorf("roleStatement(%q) = %q, %q, %v", c.line, role, rest, ok)
		}
	}
	for _, line := range []string{"GRANT a TO b;", "CREATE ROLE \"unterminated;", "CREATE ROLE ;"} {
		if _, _, ok := roleStatement(line, "CREATE ROLE "); ok {
			t.Errorf("roleStatement(%q) read a role", line)
		}
	}
}
