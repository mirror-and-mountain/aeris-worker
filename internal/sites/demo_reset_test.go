package sites

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestDemoResetUsesActualPrefixAndValidatesBeforeDeleting(t *testing.T) {
	php, err := exec.LookPath("php")
	if err != nil {
		t.Skip("PHP is required to exercise the demo reset program")
	}
	code := `
const ARRAY_N = 1;
class FakeDatabase {
    public $base_prefix = "custom_";
    public $users = "custom_users";
    public $usermeta = "custom_usermeta";
    public $options = "custom_options";
    public $last_error = "";
    public $queries = [];
    public function get_results($query, $format) { return json_decode(getenv("DEMO_TEST_TABLES"), true); }
    public function query($query) { $this->queries[] = $query; return true; }
}
$wpdb = new FakeDatabase();
function validate_username($value) { return $value === "demo"; }
function is_email($value) { return $value === "demo@example.test"; }
function wp_insert_user($value) { return 7; }
function is_wp_error($value) { return false; }
function user_can($id, $capability) { return $id === 7 && $capability === "manage_options"; }
ob_start();
(function () {` + demoResetProgram + `})();
$status = ob_get_clean();
echo json_encode(["result" => json_decode($status, true), "queries" => $wpdb->queries]);
`
	rows := [][]string{{"custom_users", "BASE TABLE"}, {"custom_usermeta", "BASE TABLE"},
		{"custom_posts", "BASE TABLE"}, {"custom_options", "BASE TABLE"}, {"custom_view", "VIEW"}, {"other_data", "BASE TABLE"}}
	admin := WordPressAdministratorRequest{Username: "demo", Email: "demo@example.test", Password: "strong-password-123"}
	for _, tc := range []struct {
		name   string
		tables []string
		rows   [][]string
		want   string
		count  int
	}{
		{"mandatory users and selected table", []string{"custom_posts", "custom_users"}, rows, "created", 3},
		{"unknown table", []string{"custom_missing"}, rows, "invalid_tables", 0},
		{"other prefix", []string{"other_data"}, rows, "invalid_tables", 0},
		{"view", []string{"custom_view"}, rows, "invalid_tables", 0},
		{"missing mandatory table", []string{}, rows[1:], "invalid_tables", 0},
		{"invalid identifier", []string{"custom_posts`; DROP TABLE custom_users"}, rows, "invalid_tables", 0},
		{"essential options table", []string{"custom_options"}, rows, "invalid_tables", 0},
		{"multisite", []string{}, append(append([][]string{}, rows...), []string{"custom_blogs", "BASE TABLE"}, []string{"custom_site", "BASE TABLE"}, []string{"custom_sitemeta", "BASE TABLE"}), "multisite", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, err := json.Marshal(map[string]any{"administrator": admin, "tables": tc.tables})
			if err != nil {
				t.Fatal(err)
			}

			encodedRows, err := json.Marshal(tc.rows)
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(php, "-n", "-r", code)
			cmd.Env = append(os.Environ(), "DEMO_TEST_TABLES="+string(encodedRows))
			cmd.Stdin = bytes.NewReader(data)
			output, err := cmd.CombinedOutput()
			var result struct {
				Result  struct{ Status string } `json:"result"`
				Queries []string                `json:"queries"`
			}
			if err != nil || json.Unmarshal(output, &result) != nil || result.Result.Status != tc.want || len(result.Queries) != tc.count {
				t.Fatalf("reset = %s (%v), want %s and %d queries", output, err, tc.want, tc.count)
			}
			if tc.count > 0 && (!strings.Contains(result.Queries[0], "`custom_usermeta`") ||
				!strings.Contains(result.Queries[1], "`custom_users`")) {
				t.Fatalf("mandatory tables not reset: %#v", result.Queries)
			}
		})
	}
}

func TestDemoRestoreRejectsDatabaseAndObjectCacheDropIns(t *testing.T) {
	for _, name := range []string{"object-cache.php", "db.php"} {
		t.Run(name, func(t *testing.T) {
			stage := t.TempDir()
			content := filepath.Join(stage, "files", "public", "wp-content")
			if err := os.MkdirAll(content, 0700); err != nil {
				t.Fatal(err)
			}
			if err := validateDemoRestoreFiles(stage); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(content, name), []byte("<?php"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := validateDemoRestoreFiles(stage); err == nil {
				t.Fatalf("unsafe %s drop-in was accepted", name)
			}
		})
	}
}
