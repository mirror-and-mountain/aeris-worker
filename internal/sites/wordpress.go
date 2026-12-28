package sites

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/mail"
	"strings"
	"time"

	"github.com/mirror-and-mountain/aeris-worker/internal/apps"
)

var ErrWordPressUserExists = errors.New("WordPress username or email already exists")

type WordPressAdministratorRequest struct {
	Username string `json:"username"`
	Email    string `json:"email"`
	Password string `json:"password"`
}

type inputRunner interface {
	RunInput(context.Context, string, []string, []string, io.Reader, io.Writer) error
}

// CreateWordPressAdministrator adds an administrator without modifying an existing account.
func (m *Manager) CreateWordPressAdministrator(slug string, request WordPressAdministratorRequest) error {
	if err := validateWordPressAdministrator(request); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, err := m.lifecycleRecord(slug)
	if err != nil {
		return err
	}
	if err := requireCapability(rec.Application, apps.WordPressAdmin); err != nil {
		return err
	}
	if err := m.syncConflictLocked(rec); err != nil {
		return err
	}
	if rec.Status != "ready" {
		return fmt.Errorf("%w: site must be running", ErrConflict)
	}
	runner, ok := m.runner.(inputRunner)
	if !ok {
		return errors.New("worker command runner cannot provide private input")
	}
	input, err := json.Marshal(request)
	if err != nil {
		return errors.New("cannot encode WordPress administrator details")
	}
	code := `$d=json_decode(stream_get_contents(STDIN),true);
if (!is_array($d) || !validate_username($d["username"]) || !is_email($d["email"])) { echo '{"status":"invalid"}'; return; }
if (username_exists($d["username"]) || email_exists($d["email"])) { echo '{"status":"exists"}'; return; }
$id=wp_insert_user(["user_login"=>$d["username"],"user_email"=>$d["email"],"user_pass"=>$d["password"],"role"=>"administrator"]);
if (is_wp_error($id)) { echo wp_json_encode(["status"=>in_array($id->get_error_code(),["existing_user_login","existing_user_email"],true) ? "exists" : "failed"]); return; }
echo '{"status":"created"}';`
	args := append(m.composeArgs(rec, "compose.yaml"),
		"exec", "-T", appService, "wp", "--path=/var/www/html/public", "eval", code,
		"--skip-plugins", "--skip-themes", "--no-color")
	ctx, cancel := context.WithTimeout(m.ctx, 30*time.Second)
	defer cancel()
	output := &boundedOutput{limit: 4096}
	if err := runner.RunInput(ctx, m.engine, args, m.environment(rec, Request{}), bytes.NewReader(input), output); err != nil {
		return errors.New("WordPress administrator creation was not confirmed; inspect the site before retrying")
	}
	var result struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(output.buffer.Bytes(), &result); err != nil {
		return errors.New("WordPress administrator creation was not confirmed; inspect the site before retrying")
	}
	switch result.Status {
	case "created":
		return nil
	case "exists":
		return ErrWordPressUserExists
	case "invalid":
		return fmt.Errorf("%w: WordPress rejected the username or email", ErrInvalid)
	default:
		return errors.New("WordPress administrator creation was not confirmed; inspect the site before retrying")
	}
}

func validateWordPressAdministrator(request WordPressAdministratorRequest) error {
	address, err := mail.ParseAddress(request.Email)
	if strings.TrimSpace(request.Username) == "" || len(request.Username) > 60 || strings.ContainsAny(request.Username, "\x00\r\n") ||
		err != nil || address.Address != request.Email || len(request.Email) > 254 ||
		len(request.Password) < 12 || len(request.Password) > 256 || strings.ContainsAny(request.Password, "\x00\r\n") {
		return fmt.Errorf("%w: invalid WordPress administrator details", ErrInvalid)
	}
	return nil
}

// RefreshWordPressInformation reads live WordPress details without changing the site identifier.
func (m *Manager) RefreshWordPressInformation(slug string) (Site, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, err := m.lifecycleRecord(slug)
	if err != nil {
		return Site{}, err
	}
	if err := requireCapability(rec.Application, apps.WordPressCLI); err != nil {
		return Site{}, err
	}
	if rec.Status != "ready" {
		return Site{}, fmt.Errorf("%w: site must be running to refresh WordPress details", ErrConflict)
	}

	ctx, cancel := context.WithTimeout(m.ctx, 8*time.Second)
	defer cancel()
	args := append(m.composeArgs(rec, "compose.yaml"),
		"exec", "-T", appService, "wp", "--path=/var/www/html/public", "eval",
		`echo wp_json_encode(["title" => get_option("blogname"), "url" => get_option("home")]);`,
		"--skip-plugins", "--skip-themes", "--no-color")
	output := &boundedOutput{limit: 4096}
	if err := m.runner.Run(ctx, m.engine, args, m.environment(rec, Request{}), output); err != nil {
		return Site{}, fmt.Errorf("read WordPress information: %w", err)
	}
	var information struct {
		Title string `json:"title"`
		URL   string `json:"url"`
	}
	if err := json.Unmarshal(output.buffer.Bytes(), &information); err != nil {
		return Site{}, errors.New("WordPress returned invalid site information")
	}
	title, url := information.Title, strings.TrimRight(information.URL, "/")
	if strings.TrimSpace(title) == "" || len(title) > 160 || strings.ContainsAny(title, "\r\n") ||
		(url != fmt.Sprintf("http://localhost:%d", rec.Port) && !validPublicURL(url)) {
		return Site{}, errors.New("WordPress returned an invalid site title or URL")
	}
	if rec.ManagedIngress && url != rec.URL {
		return Site{}, fmt.Errorf("%w: release managed ingress before changing the site URL", ErrConflict)
	}
	rec.Title = title
	rec.URL = url
	if err := m.writeRecord(rec); err != nil {
		return Site{}, err
	}
	return m.siteWithReservationLocked(rec)
}

type boundedOutput struct {
	buffer bytes.Buffer
	limit  int
}

func (w *boundedOutput) Write(p []byte) (int, error) {
	if len(p) > w.limit-w.buffer.Len() {
		return 0, errors.New("WordPress command output exceeded limit")
	}
	return w.buffer.Write(p)
}
