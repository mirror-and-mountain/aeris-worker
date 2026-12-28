package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/mirror-and-mountain/aeris-worker/internal/apps"
	"github.com/mirror-and-mountain/aeris-worker/internal/sites"
)

func runSite(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "Usage: aeris site create|list|status|update-information|address|start|stop|remove|abort|delete|ssh")
		return 2
	}
	endpoint, token, err := workerConnection()
	if err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		return 2
	}
	method, path := http.MethodGet, "/v1/sites"
	var body io.Reader
	switch args[0] {
	case "ssh":
		if len(args) < 3 {
			fmt.Fprintln(stderr, "Usage: aeris site ssh status|enable|disable <slug> [--key-file PATH ...] [--port N]")
			return 2
		}
		action := args[1]
		if action == "status" || action == "disable" {
			if len(args) != 3 || args[2] == "" {
				fmt.Fprintln(stderr, "Usage: aeris site ssh status|disable <slug>")
				return 2
			}
			path += "/" + url.PathEscape(args[2]) + "/ssh"
			if action == "disable" {
				method = http.MethodDelete
			}
		} else if action == "enable" {
			flags := flag.NewFlagSet("site ssh enable", flag.ContinueOnError)
			flags.SetOutput(stderr)
			var paths stringList
			var port int
			flags.Var(&paths, "key-file", "public key file (repeatable)")
			flags.IntVar(&port, "port", 0, "SSH port (0 selects one)")
			flagArgs := args[2:]
			slug := ""
			if len(flagArgs) > 0 && !strings.HasPrefix(flagArgs[0], "-") {
				slug, flagArgs = flagArgs[0], flagArgs[1:]
			}
			if err := flags.Parse(flagArgs); err != nil {
				return 2
			}
			if slug == "" && flags.NArg() == 1 {
				slug = flags.Arg(0)
			} else if flags.NArg() != 0 {
				slug = ""
			}
			if slug == "" || len(paths) == 0 || len(paths) > 32 {
				fmt.Fprintln(stderr, "Usage: aeris site ssh enable <slug> --key-file PATH [--key-file PATH ...] [--port N]")
				return 2
			}
			request := sites.SSHRequest{Port: port}
			for _, name := range paths {
				file, err := os.Open(name)
				if err != nil {
					fmt.Fprintf(stderr, "Error opening public key file: %v\n", err)
					return 1
				}
				key, readErr := io.ReadAll(io.LimitReader(file, 8194))
				closeErr := file.Close()
				if readErr != nil || closeErr != nil || len(key) > 8193 {
					fmt.Fprintln(stderr, "Error reading public key file.")
					return 1
				}
				request.PublicKeys = append(request.PublicKeys, strings.TrimSuffix(strings.TrimSuffix(string(key), "\n"), "\r"))
			}
			data, err := json.Marshal(request)
			if err != nil {
				fmt.Fprintf(stderr, "Error encoding SSH request: %v\n", err)
				return 1
			}
			method, body = http.MethodPut, bytes.NewReader(data)
			path += "/" + url.PathEscape(slug) + "/ssh"
		} else {
			fmt.Fprintln(stderr, "Usage: aeris site ssh status|enable|disable <slug>")
			return 2
		}
	case "create":
		flags := flag.NewFlagSet("site create", flag.ContinueOnError)
		flags.SetOutput(stderr)
		var request sites.Request
		flags.StringVar(&request.Slug, "slug", "", "site and theme slug")
		flags.StringVar(&request.Application, "application", "", "hosted application: "+strings.Join(apps.IDs(), ", "))
		flags.StringVar(&request.ThemeSlug, "theme-slug", "", "stable theme folder slug")
		flags.StringVar(&request.Environment, "environment", "", "development (default), staging or production")
		flags.StringVar(&request.SourceSiteSlug, "source-site-slug", "", "same-worker development root for a site theme copy")
		flags.StringVar(&request.Title, "title", "", "site title")
		flags.IntVar(&request.Port, "port", 0, "local HTTP port")
		flags.BoolVar(&request.AutoPort, "auto-port", false, "let the worker select a local HTTP port instead of --port")
		flags.StringVar(&request.PublicURL, "public-url", "", "HTTPS origin served through separate trusted ingress")
		flags.StringVar(&request.AdminUser, "admin-user", "", "initial site administrator username")
		flags.StringVar(&request.AdminEmail, "admin-email", "", "initial site administrator email")
		flags.StringVar(&request.Source, "source", "", "theme source: composer (default), git or site")
		flags.StringVar(&request.SourceRepository, "source-repository", "", "credential-free HTTPS Git repository URL")
		flags.StringVar(&request.SourceRef, "source-ref", "", "optional Git branch or tag")
		resources := flags.String("resources-json", "", "service resource limits as a JSON object")
		passwordStdin := flags.Bool("password-stdin", false, "read the initial site administrator password from standard input")
		if err := flags.Parse(args[1:]); err != nil || flags.NArg() != 0 || !*passwordStdin || *resources == "" {
			fmt.Fprintln(stderr, "Error: provide the site options, --resources-json and --password-stdin.")
			return 2
		}
		if *resources != "" {
			var allocation sites.ResourceAllocation
			decoder := json.NewDecoder(strings.NewReader(*resources))
			decoder.DisallowUnknownFields()
			if decoder.Decode(&allocation) != nil || decoder.Decode(&struct{}{}) != io.EOF {
				fmt.Fprintln(stderr, "Error: invalid service resource limits.")
				return 2
			}
			request.Resources = &allocation
		}
		password, err := io.ReadAll(io.LimitReader(stdin, 258))
		if err != nil || len(password) > 257 {
			fmt.Fprintln(stderr, "Error: could not read the administrator password.")
			return 2
		}
		request.AdminPassword = strings.TrimSuffix(strings.TrimSuffix(string(password), "\n"), "\r")
		data, err := json.Marshal(request)
		if err != nil {
			fmt.Fprintf(stderr, "Error encoding site request: %v\n", err)
			return 1
		}
		body = bytes.NewReader(data)
		method = http.MethodPost
	case "list":
		if len(args) != 1 {
			fmt.Fprintln(stderr, "Usage: aeris site list")
			return 2
		}
	case "status":
		if len(args) != 2 {
			fmt.Fprintln(stderr, "Usage: aeris site status <slug>")
			return 2
		}
		path += "/" + url.PathEscape(args[1])
	case "update-information":
		if len(args) != 2 {
			fmt.Fprintln(stderr, "Usage: aeris site update-information <slug>")
			return 2
		}
		path += "/" + url.PathEscape(args[1]) + "/refresh-wordpress"
		method = http.MethodPost
	case "address":
		if len(args) != 4 {
			fmt.Fprintln(stderr, "Usage: aeris site address <slug> <expected-url> <new-https-url>")
			return 2
		}
		data, err := json.Marshal(map[string]string{"expected_url": args[2], "public_url": args[3]})
		if err != nil {
			fmt.Fprintf(stderr, "Error encoding address request: %v\n", err)
			return 1
		}
		path += "/" + url.PathEscape(args[1]) + "/address"
		method, body = http.MethodPost, bytes.NewReader(data)
	case "start", "stop", "remove":
		if len(args) != 2 {
			fmt.Fprintf(stderr, "Usage: aeris site %s <slug>\n", args[0])
			return 2
		}
		path += "/" + url.PathEscape(args[1]) + "/" + args[0]
		method = http.MethodPost
	case "abort":
		if len(args) != 4 || args[2] != "--confirm" || args[1] != args[3] || args[1] == "" {
			fmt.Fprintln(stderr, "Usage: aeris site abort <slug> --confirm <slug>")
			return 2
		}
		data, err := json.Marshal(map[string]string{"confirmation": args[3]})
		if err != nil {
			fmt.Fprintf(stderr, "Error encoding abort request: %v\n", err)
			return 1
		}
		fmt.Fprintln(stderr, "Warning: interrupted data may be inconsistent. This leaves an inspection fence; automated release is not available.")
		path += "/" + url.PathEscape(args[1]) + "/abort"
		method, body = http.MethodPost, bytes.NewReader(data)
	case "delete":
		if len(args) != 4 || args[2] != "--confirm" || args[1] != args[3] || args[1] == "" {
			fmt.Fprintln(stderr, "Usage: aeris site delete <slug> --confirm <slug>")
			return 2
		}
		data, err := json.Marshal(map[string]string{"confirmation": args[3]})
		if err != nil {
			fmt.Fprintf(stderr, "Error encoding delete request: %v\n", err)
			return 1
		}
		path += "/" + url.PathEscape(args[1])
		method = http.MethodDelete
		body = bytes.NewReader(data)
	default:
		fmt.Fprintln(stderr, "Usage: aeris site create|list|status|update-information|address|start|stop|remove|abort|delete|ssh")
		return 2
	}
	request, err := http.NewRequestWithContext(ctx, method, endpoint+path, body)
	if err != nil {
		fmt.Fprintf(stderr, "Error creating worker request: %v\n", err)
		return 1
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Accept", "application/json")
	if method == http.MethodPost || method == http.MethodPut || method == http.MethodDelete {
		request.Header.Set("Content-Type", "application/json")
	}

	transport, err := workerTransport()
	if err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		return 2
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 150 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	response, err := client.Do(request)
	if err != nil {
		fmt.Fprintf(stderr, "Error contacting worker: %v\n", err)
		return 1
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		message, readErr := io.ReadAll(io.LimitReader(response.Body, 2048))
		if readErr != nil {
			fmt.Fprintf(stderr, "Error reading worker response: %v\n", readErr)
			return 1
		}
		fmt.Fprintf(stderr, "Worker returned HTTP %d: %s\n", response.StatusCode, strings.TrimSpace(string(message)))
		return 1
	}
	if _, err := io.Copy(stdout, io.LimitReader(response.Body, 1<<20)); err != nil {
		fmt.Fprintf(stderr, "Error reading worker response: %v\n", err)
		return 1
	}
	return 0
}

type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ", ") }
func (s *stringList) Set(value string) error {
	*s = append(*s, value)
	return nil
}

func workerConnection() (string, string, error) {
	raw := os.Getenv("AERIS_WORKER_URL")
	if raw == "" {
		raw = "http://127.0.0.1:8081"
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", "", fmt.Errorf("AERIS_WORKER_URL must be an HTTPS URL or a loopback HTTP URL")
	}
	host := parsed.Hostname()
	if parsed.Scheme != "https" && !(parsed.Scheme == "http" && (host == "localhost" || host == "127.0.0.1" || host == "::1")) {
		return "", "", fmt.Errorf("AERIS_WORKER_URL must be an HTTPS URL or a loopback HTTP URL")
	}
	token, err := apiToken()
	if err != nil {
		return "", "", err
	}
	return strings.TrimRight(raw, "/"), token, nil
}
