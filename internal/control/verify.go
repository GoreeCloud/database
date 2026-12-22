package control

import (
	"context"
	"fmt"
	"slices"

	"github.com/GoreeCloud/database/internal/provision"
)

// Verify compares the engine with the plan and lists every difference. It only
// reads: a difference is reported, never silently repaired. Inside a project it
// reads system catalogs only, because selecting from a project's own relation
// could run that project's code as the service role.
func (m *Manager) Verify(ctx context.Context, project string) ([]string, error) {
	plan, err := provision.Preview(project)
	if err != nil {
		return nil, err
	}
	conn, err := m.open(ctx, project, true)
	if err != nil {
		return nil, err
	}
	defer closeConn(conn)
	if err := requireReady(ctx, conn, project); err != nil {
		return nil, err
	}
	return job{m, conn, plan}.drift(ctx)
}

func (j job) drift(ctx context.Context) ([]string, error) {
	found := []string{}
	compare := func(q querier, want []string, sql string, args ...any) error {
		got, err := texts(ctx, q, sql, args...)
		if err != nil {
			return fmt.Errorf("read engine state: %w", err)
		}
		for _, w := range want {
			if !slices.Contains(got, w) {
				found = append(found, "missing: "+w)
			}
		}
		for _, g := range got {
			if !slices.Contains(want, g) {
				found = append(found, "unexpected: "+g)
			}
		}
		return nil
	}
	p, service := j.plan, j.service()
	var names, roles, members, settings []string
	locked := []string{p.OwnerRole, p.DeployRole} // Deploy opens only during a run.
	for _, r := range roleNames(p) {
		login := "-" // Login of the other roles depends on issued credentials.
		if slices.Contains(locked, r[1]) {
			login = "f"
		}
		names = append(names, r[1])
		roles = append(roles, fmt.Sprintf("role %s super=f createdb=f createrole=f replication=f bypassrls=f inherit=f login=%s limit=%d marker=%s",
			r[1], login, connectionLimit(r[0]), marker(p.Project, r[0])))
		members = append(members, fmt.Sprintf("member %s of %s admin=t inherit=f set=f", service, r[1]))
		if r[0] != "owner" {
			for _, s := range roleSettings(r[0]) {
				settings = append(settings, fmt.Sprintf("setting %s in %s %s", r[1], p.Database, s))
			}
		}
	}
	for _, r := range []string{p.MigrationRole, p.DeployRole} {
		members = append(members, fmt.Sprintf("member %s of %s admin=f inherit=f set=t", r, p.OwnerRole))
	}

	if err := compare(j.conn, roles, `
		SELECT format('role %s super=%s createdb=%s createrole=%s replication=%s bypassrls=%s inherit=%s login=%s limit=%s marker=%s',
		       rolname, rolsuper, rolcreatedb, rolcreaterole, rolreplication, rolbypassrls, rolinherit,
		       CASE WHEN rolname = ANY($2) THEN CASE WHEN rolcanlogin THEN 't' ELSE 'f' END ELSE '-' END,
		       rolconnlimit, coalesce(shobj_description(oid, 'pg_authid'), ''))
		  FROM pg_roles WHERE rolname = ANY($1)`, names, locked); err != nil {
		return nil, err
	}
	if err := compare(j.conn, members, `
		SELECT format('member %s of %s admin=%s inherit=%s set=%s', pg_get_userbyid(member), pg_get_userbyid(roleid),
		       admin_option, inherit_option, set_option)
		  FROM pg_auth_members
		 WHERE pg_get_userbyid(roleid) = ANY($1) OR pg_get_userbyid(member) = ANY($1)`, names); err != nil {
		return nil, err
	}
	if err := compare(j.conn, settings, `
		SELECT format('setting %s in %s %s', pg_get_userbyid(setrole), coalesce(datname, '*'), item)
		  FROM pg_db_role_setting LEFT JOIN pg_database d ON d.oid = setdatabase, unnest(setconfig) item
		 WHERE pg_get_userbyid(setrole) = ANY($1) OR datname = $2`, names, p.Database); err != nil {
		return nil, err
	}
	if err := compare(j.conn, []string{fmt.Sprintf("database %s owner=%s open=t limit=%d encoding=UTF8 provider=b locale=C.UTF-8",
		p.Database, p.OwnerRole, databaseConnections)}, `
		SELECT format('database %s owner=%s open=%s limit=%s encoding=%s provider=%s locale=%s', datname,
		       pg_get_userbyid(datdba), datallowconn, datconnlimit, pg_encoding_to_char(encoding), datlocprovider, datlocale)
		  FROM pg_database WHERE datname = $1`, p.Database); err != nil {
		return nil, err
	}
	if len(found) > 0 {
		// The inner checks need a database that is at least reachable as planned.
		slices.Sort(found)
		return found, nil
	}

	acl := func(object, grantee string, privileges ...string) (out []string) {
		for _, v := range privileges {
			out = append(out, fmt.Sprintf("%s: %s may %s", object, grantee, v))
		}
		return out
	}
	const explode = `SELECT format('%s: %s may %s%s', object, CASE WHEN grantee = 0 THEN 'PUBLIC' ELSE pg_get_userbyid(grantee) END,
		privilege_type, CASE WHEN is_grantable THEN ' with grant option' ELSE '' END) FROM `
	database := acl("database", p.OwnerRole, "CONNECT", "CREATE", "TEMPORARY")
	for _, r := range []string{p.MigrationRole, p.ApplicationRole, p.ReaderRole, p.DeployRole, p.APIRole, service} {
		database = append(database, acl("database", r, "CONNECT")...)
	}
	if err := compare(j.conn, database, explode+`(SELECT 'database' AS object, a.* FROM pg_database,
		aclexplode(coalesce(datacl, acldefault('d', datdba))) a WHERE datname = $1)`, p.Database); err != nil {
		return nil, err
	}

	inside, err := j.m.engine.Connect(ctx, p.Database)
	if err != nil {
		return nil, err
	}
	defer closeConn(inside)
	schemas := slices.Concat(
		acl("schema app", p.OwnerRole, "CREATE", "USAGE"),
		acl("schema app", p.ApplicationRole, "USAGE"),
		acl("schema app", p.ReaderRole, "USAGE"),
		acl("schema app", p.APIRole, "USAGE"),
		acl("schema gc_meta", p.OwnerRole, "CREATE", "USAGE"),
		acl("schema gc_meta", p.APIRole, "USAGE"),
		acl("schema public", "pg_database_owner", "CREATE", "USAGE"))
	if err := compare(inside, schemas, explode+`(SELECT 'schema ' || nspname AS object, a.* FROM pg_namespace,
		aclexplode(coalesce(nspacl, acldefault('n', nspowner))) a WHERE nspname IN ('app', 'public', 'gc_meta'))`); err != nil {
		return nil, err
	}
	defaults := slices.Concat(
		acl("default * f", p.OwnerRole, "EXECUTE"),
		acl("default app r", p.ApplicationRole, "SELECT", "INSERT", "UPDATE", "DELETE"),
		acl("default app r", p.ReaderRole, "SELECT"),
		acl("default app S", p.ApplicationRole, "USAGE", "SELECT"),
		acl("default app f", p.ApplicationRole, "EXECUTE"))
	if err := compare(inside, defaults, explode+`(SELECT format('default %s %s', coalesce(nspname, '*'), defaclobjtype) AS object, a.*
		FROM pg_default_acl LEFT JOIN pg_namespace n ON n.oid = defaclnamespace, aclexplode(defaclacl) a)`); err != nil {
		return nil, err
	}
	// Objects a project created must stay with its owner and closed to PUBLIC.
	if err := compare(inside, nil, `
		WITH user_schema AS (SELECT oid, nspname, nspowner, nspacl FROM pg_namespace
			WHERE nspname <> 'information_schema' AND nspname !~ '^pg_'),
		object AS (
			SELECT 'relation' AS kind, nspname, relname AS name, relowner AS owner, relacl AS acl
			  FROM pg_class JOIN user_schema s ON s.oid = relnamespace
			UNION ALL
			SELECT 'function', nspname, proname, proowner, coalesce(proacl, acldefault('f', proowner))
			  FROM pg_proc JOIN user_schema s ON s.oid = pronamespace
			UNION ALL
			SELECT 'schema', nspname, nspname, nspowner, nspacl FROM user_schema WHERE nspname <> 'public')
		SELECT format('%s %s.%s owned by %s', kind, nspname, name, pg_get_userbyid(owner))
		  FROM object WHERE pg_get_userbyid(owner) <> $1
		UNION
		SELECT format('%s %s.%s open to PUBLIC', kind, nspname, name)
		  FROM object WHERE EXISTS (SELECT FROM aclexplode(acl) WHERE grantee = 0)`, p.OwnerRole); err != nil {
		return nil, err
	}
	slices.Sort(found)
	return found, nil
}
