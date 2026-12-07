package sites

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

type privateInputRunner interface {
	RunInputSplit(context.Context, string, []string, []string, io.Reader, io.Writer, io.Writer) error
}

const demoResetProgram = `
$data = json_decode(stream_get_contents(STDIN), true);
if (!is_array($data) || !isset($data["administrator"], $data["tables"]) ||
    !is_array($data["administrator"]) || !is_array($data["tables"])) {
    echo '{"status":"invalid"}'; return;
}
$admin = $data["administrator"];
if (!isset($admin["username"], $admin["email"], $admin["password"]) ||
    !validate_username($admin["username"]) || !is_email($admin["email"])) {
    echo '{"status":"invalid"}'; return;
}
global $wpdb;
$rows = $wpdb->get_results("SHOW FULL TABLES", ARRAY_N);
if (!is_array($rows) || $wpdb->last_error !== "") {
    echo '{"status":"failed"}'; return;
}
$available = [];
foreach ($rows as $row) {
    if (isset($row[0], $row[1]) && $row[1] === "BASE TABLE") {
        $available[$row[0]] = true;
    }
}
if (isset($available[$wpdb->base_prefix . "blogs"]) &&
    isset($available[$wpdb->base_prefix . "site"]) &&
    isset($available[$wpdb->base_prefix . "sitemeta"])) {
    echo '{"status":"multisite"}'; return;
}
$tables = array_unique(array_merge([$wpdb->usermeta, $wpdb->users], $data["tables"]));
foreach ($tables as $table) {
    if (!is_string($table) || !preg_match('/\A[A-Za-z0-9_]{1,64}\z/D', $table) ||
        !str_starts_with($table, $wpdb->base_prefix) || !isset($available[$table]) ||
        $table === $wpdb->options) {
        echo '{"status":"invalid_tables"}'; return;
    }
}
foreach ($tables as $table) {
    if ($wpdb->query("DELETE FROM \x60" . $table . "\x60") === false) {
        echo '{"status":"failed"}'; return;
    }
}
$id = wp_insert_user(["user_login" => $admin["username"], "user_email" => $admin["email"],
    "user_pass" => $admin["password"], "role" => "administrator"]);
if (is_wp_error($id) || !user_can($id, "manage_options")) {
    echo '{"status":"failed"}'; return;
}
echo '{"status":"created"}';
`

func validateDemoRestoreFiles(stage string) error {
	content := filepath.Join(stage, "files", "public", "wp-content")
	for _, name := range []string{"object-cache.php", "db.php"} {
		_, err := os.Lstat(filepath.Join(content, name))
		if err == nil {
			return fmt.Errorf("demo source contains unsupported WordPress drop-in %s", name)
		}
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("inspect demo source drop-in %s: %w", name, err)
		}
	}
	return nil
}

func (m *Manager) resetDemoData(ctx context.Context, rec record, tables []string, administrator WordPressAdministratorRequest) error {
	runner, ok := m.runner.(privateInputRunner)
	if !ok {
		return errors.New("worker command runner cannot provide private input")
	}
	if tables == nil {
		tables = []string{}
	}
	input, err := json.Marshal(struct {
		Administrator WordPressAdministratorRequest `json:"administrator"`
		Tables        []string                      `json:"tables"`
	}{administrator, tables})
	if err != nil {
		return errors.New("cannot encode demo reset request")
	}
	args := m.siteComposeArgs(rec, "run", "-T", "--rm", "--no-deps", "--env", "WP_CLI_CONFIG_PATH=/dev/null",
		"--entrypoint", "wp", "wordpress", "--path=/var/www/html/public", "--skip-plugins",
		"--skip-themes", "--no-color", "eval", demoResetProgram)
	output := &boundedOutput{limit: 4096}
	if err := runner.RunInputSplit(ctx, m.engine, args, m.environment(rec, Request{}), bytes.NewReader(input), output, io.Discard); err != nil {
		return errors.New("demo data reset was not confirmed")
	}
	var result struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(output.buffer.Bytes(), &result); err != nil {
		return errors.New("demo data reset or administrator creation was not confirmed")
	}
	switch result.Status {
	case "created":
		return nil
	case "invalid_tables":
		return errors.New("one or more demo reset tables are missing or invalid")
	case "multisite":
		return errors.New("WordPress multisite demo sources are not supported")
	default:
		return errors.New("demo data reset or administrator creation was not confirmed")
	}
}
