package schema

import (
	"database/sql"
	"regexp"
	"strings"
	"testing"

	_ "github.com/glebarez/go-sqlite"
)

func TestAdminSchemaUsesHardDeleteWithoutInitialSecretTombstone(t *testing.T) {
	raw := AdminSQL()
	if strings.Contains(raw, "c_is_deleted") {
		t.Fatalf("admin schema must not keep soft-delete column c_is_deleted")
	}
	if strings.Contains(raw, "c_expected_hash") {
		t.Fatalf("admin schema must not keep write-only column c_expected_hash")
	}
	if strings.Contains(raw, "t_deleted_initial_secrets") {
		t.Fatalf("admin schema must not keep retired table t_deleted_initial_secrets")
	}
	if strings.Contains(raw, "t_host_gateway_status") {
		t.Fatalf("admin schema must not keep retired table t_host_gateway_status")
	}
	for _, required := range []string{
		"UNIQUE (c_secret_id)",
		"c_ctime INTEGER NOT NULL",
		"ON DELETE CASCADE",
	} {
		if !strings.Contains(raw, required) {
			t.Fatalf("admin schema missing %q", required)
		}
	}
}

func TestHostTopologySchemaEnforcesReferencesAndCascades(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(AdminSQL()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO t_hosts (c_host_id, c_address) VALUES ('control', 'control.example.test')`); err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		`INSERT INTO t_hosts (c_host_id, c_address, c_status) VALUES ('invalid', 'invalid.example.test', 'active')`,
		`INSERT INTO t_hosts (c_host_id, c_address) VALUES ('duplicate', 'control.example.test')`,
		`INSERT INTO t_deployments (c_host_id, c_component_id) VALUES ('missing', 'admin')`,
		`INSERT INTO t_deployments (c_host_id, c_component_id, c_status) VALUES ('control', 'admin', 'active')`,
	} {
		if _, err := db.Exec(statement); err == nil {
			t.Fatalf("schema accepted invalid input: %s", statement)
		}
	}
	if _, err := db.Exec(`INSERT INTO t_deployments (c_host_id, c_component_id) VALUES ('control', 'admin')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DELETE FROM t_hosts WHERE c_host_id = 'control'`); err != nil {
		t.Fatalf("deleting host should cascade to dependent tables: %v", err)
	}
	for _, table := range []string{"t_deployments"} {
		var count int
		if err := db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Fatalf("expected cascade delete on %s, got %d remaining rows", table, count)
		}
	}
}

func TestAdminSchemaExcludesRetiredDeploymentTables(t *testing.T) {
	for _, table := range []string{"t_service_deployments", "t_gateway_nodes"} {
		if strings.Contains(AdminSQL(), table) {
			t.Fatalf("retired deployment table remains: %s", table)
		}
	}
}

func TestAdminSchemaContainsNoUserActionsUpgradePath(t *testing.T) {
	raw := AdminSQL()
	for _, statement := range []string{
		"CREATE TABLE IF NOT EXISTS t_user_actions",
		"DROP TABLE IF EXISTS t_user_actions",
	} {
		if strings.Contains(raw, statement) {
			t.Fatalf("admin schema must not contain retired user-actions statement %q", statement)
		}
	}
}

func TestAdminSchemaExcludesLegacyHostMonitorHistory(t *testing.T) {
	if strings.Contains(AdminSQL(), "t_host_monitor_history") {
		t.Fatal("admin schema must not create the legacy host monitor history table")
	}
}

func TestAdminSchemaSupportsSetupWithoutStateTable(t *testing.T) {
	raw := AdminSQL()
	if strings.Contains(raw, "t_system_setup") {
		t.Fatal("setup status must be derived from domain records, not t_system_setup")
	}
	for _, required := range []string{
		"idx_users_username",
		"UNIQUE (c_secret_id)",
		"cloud=云厂商凭据",
	} {
		if !strings.Contains(raw, required) {
			t.Fatalf("admin schema setup contract missing %q", required)
		}
	}
}

func TestAdminSchemaExcludesRetiredSingleUserAndSSHTables(t *testing.T) {
	raw := AdminSQL()
	for _, table := range []string{"t_space_members", "t_login_history", "t_ssh_host", "t_ssh_host_key", "t_ssh_session"} {
		if strings.Contains(raw, table) {
			t.Fatalf("retired table remains in admin schema: %s", table)
		}
	}
	for _, column := range []string{"c_role", "c_nickname", "c_email", "c_avatar", "c_last_used_at", "c_last_used_by"} {
		// 按完整列名匹配：t_eventbus_tokens.c_role_key 不是已退役的 c_role。
		if regexp.MustCompile(`\b` + column + `\b`).MatchString(raw) {
			t.Fatalf("retired column remains in admin schema: %s", column)
		}
	}
}

func TestHostSchemaCarriesLabelAndSSHColumns(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(AdminSQL()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO t_hosts (c_host_id, c_label, c_address, c_ssh_port, c_ssh_user, c_ssh_credential) VALUES ('control', '控制机', 'control.example.test', 22, 'ubuntu', 'sealed')`); err != nil {
		t.Fatal(err)
	}
	var port int
	var credential, fingerprint string
	if err := db.QueryRow(`SELECT c_ssh_port, c_ssh_credential, c_ssh_fingerprint FROM t_hosts WHERE c_host_id = 'control'`).Scan(&port, &credential, &fingerprint); err != nil {
		t.Fatal(err)
	}
	if port != 22 || credential != "sealed" || fingerprint != "" {
		t.Fatalf("unexpected ssh columns: port=%d credential=%q fingerprint=%q", port, credential, fingerprint)
	}
	for _, statement := range []string{
		`INSERT INTO t_hosts (c_host_id, c_address, c_ssh_port, c_ssh_credential) VALUES ('bad', 'bad.example.test', 70000, 'sealed')`,
		// 端口与凭据必须同时有或同时没有。
		`INSERT INTO t_hosts (c_host_id, c_address, c_ssh_port) VALUES ('nocred', 'nocred.example.test', 22)`,
		`INSERT INTO t_hosts (c_host_id, c_address, c_ssh_credential) VALUES ('noport', 'noport.example.test', 'sealed')`,
	} {
		if _, err := db.Exec(statement); err == nil {
			t.Fatalf("schema accepted invalid ssh columns: %s", statement)
		}
	}
}

// t_secrets 只放用户秘钥（交易所、云厂商、其他）；EventBus 角色令牌在单独的 t_eventbus_tokens 里，一个角色一行。
func TestSecretSchemaOnlyKeepsUserSecrets(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(AdminSQL()); err != nil {
		t.Fatal(err)
	}
	for i, category := range []string{"exchange", "cloud", "other"} {
		if _, err := db.Exec(`INSERT INTO t_secrets (c_secret_id, c_name, c_category, c_secret_value) VALUES (?, 'n', ?, 'enc')`, "ok-"+category, category); err != nil {
			t.Fatalf("category %s (#%d) rejected: %v", category, i, err)
		}
	}
	for _, category := range []string{"ssh", "eventbus", "database", "jwt", ""} {
		if _, err := db.Exec(`INSERT INTO t_secrets (c_secret_id, c_name, c_category, c_secret_value) VALUES (?, 'n', ?, 'enc')`, "bad-"+category, category); err == nil {
			t.Fatalf("t_secrets accepted category %q", category)
		}
	}
	if _, err := db.Exec(`INSERT INTO t_eventbus_tokens (c_role_key, c_token) VALUES ('eventbus_internal_admin', 'sealed')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO t_eventbus_tokens (c_role_key, c_token) VALUES ('eventbus_internal_admin', 'again')`); err == nil {
		t.Fatal("t_eventbus_tokens accepted a second token for the same role")
	}
	var mtime int64
	if err := db.QueryRow(`SELECT c_mtime FROM t_eventbus_tokens WHERE c_role_key = 'eventbus_internal_admin'`).Scan(&mtime); err != nil {
		t.Fatal(err)
	}
	if mtime < 1_000_000_000_000 {
		t.Fatalf("t_eventbus_tokens.c_mtime = %d, want unix millis", mtime)
	}
}

func TestAdminSchemaMillisTimestampsAndSecretStatusCheck(t *testing.T) {
	raw := AdminSQL()
	if strings.Contains(raw, "DATETIME") || strings.Contains(raw, "CURRENT_TIMESTAMP") {
		t.Fatal("admin schema must use Unix millisecond INTEGER timestamps without DATETIME/CURRENT_TIMESTAMP")
	}
	if !strings.Contains(raw, "CHECK (c_status IN ('active', 'inactive'))") {
		t.Fatal("t_secrets missing CHECK constraint for c_status")
	}

	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(raw); err != nil {
		t.Fatal(err)
	}

	const minMilli int64 = 1_000_000_000_000
	if _, err := db.Exec(`INSERT INTO t_users (c_user_id, c_username, c_password_hash) VALUES ('u1', 'admin', 'hash')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO t_hosts (c_host_id, c_address) VALUES ('control', 'control.example.test')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO t_deployments (c_host_id, c_component_id) VALUES ('control', 'admin')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO t_identity_keys (c_identity, c_sign_public_key) VALUES ('moox-cli', 'key')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO t_secrets (c_secret_id, c_name, c_category, c_secret_value) VALUES ('s1', 'sec', 'other', 'enc')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO t_secrets (c_secret_id, c_name, c_category, c_secret_value, c_status) VALUES ('s2', 'bad', 'other', 'enc', 'disabled')`); err == nil {
		t.Fatal("t_secrets accepted invalid c_status 'disabled'")
	}

	for _, tc := range []struct {
		query string
	}{
		{`SELECT c_ctime, c_mtime FROM t_users WHERE c_user_id = 'u1'`},
		{`SELECT c_ctime, c_mtime FROM t_hosts WHERE c_host_id = 'control'`},
		{`SELECT c_ctime, c_mtime FROM t_deployments WHERE c_host_id = 'control' AND c_component_id = 'admin'`},
		{`SELECT c_ctime, c_mtime FROM t_secrets WHERE c_secret_id = 's1'`},
	} {
		var ctime, mtime int64
		if err := db.QueryRow(tc.query).Scan(&ctime, &mtime); err != nil {
			t.Fatalf("%s: %v", tc.query, err)
		}
		if ctime < minMilli || mtime < minMilli {
			t.Fatalf("%s: expected unix millis >= %d, got ctime=%d mtime=%d", tc.query, minMilli, ctime, mtime)
		}
	}

	var keyMtime int64
	if err := db.QueryRow(`SELECT c_mtime FROM t_identity_keys WHERE c_identity = 'moox-cli'`).Scan(&keyMtime); err != nil {
		t.Fatal(err)
	}
	if keyMtime < minMilli {
		t.Fatalf("t_identity_keys.c_mtime = %d, want >= %d", keyMtime, minMilli)
	}

	// 验证 mtime 触发器在 UPDATE 未显式改 c_mtime 时写入毫秒值。
	for _, tc := range []struct {
		reset  string
		update string
		check  string
	}{
		{
			reset:  `UPDATE t_users SET c_mtime = 1000 WHERE c_user_id = 'u1'`,
			update: `UPDATE t_users SET c_last_login_ip = '127.0.0.1' WHERE c_user_id = 'u1'`,
			check:  `SELECT c_mtime FROM t_users WHERE c_user_id = 'u1'`,
		},
		{
			reset:  `UPDATE t_hosts SET c_mtime = 1000 WHERE c_host_id = 'control'`,
			update: `UPDATE t_hosts SET c_label = 'ctrl' WHERE c_host_id = 'control'`,
			check:  `SELECT c_mtime FROM t_hosts WHERE c_host_id = 'control'`,
		},
		{
			reset:  `UPDATE t_deployments SET c_mtime = 1000 WHERE c_host_id = 'control' AND c_component_id = 'admin'`,
			update: `UPDATE t_deployments SET c_status = 'disabled' WHERE c_host_id = 'control' AND c_component_id = 'admin'`,
			check:  `SELECT c_mtime FROM t_deployments WHERE c_host_id = 'control' AND c_component_id = 'admin'`,
		},
		{
			reset:  `UPDATE t_secrets SET c_mtime = 1000 WHERE c_secret_id = 's1'`,
			update: `UPDATE t_secrets SET c_status = 'inactive' WHERE c_secret_id = 's1'`,
			check:  `SELECT c_mtime FROM t_secrets WHERE c_secret_id = 's1'`,
		},
	} {
		if _, err := db.Exec(tc.reset); err != nil {
			t.Fatalf("%s: %v", tc.reset, err)
		}
		if _, err := db.Exec(tc.update); err != nil {
			t.Fatalf("%s: %v", tc.update, err)
		}
		var mtime int64
		if err := db.QueryRow(tc.check).Scan(&mtime); err != nil {
			t.Fatalf("%s: %v", tc.check, err)
		}
		if mtime < minMilli {
			t.Fatalf("%s: trigger produced mtime=%d, want >= %d", tc.check, mtime, minMilli)
		}
	}
}
