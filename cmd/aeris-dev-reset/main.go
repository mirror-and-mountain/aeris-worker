// Command aeris-dev-reset clears the native worker for an Aeris development checkout.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/mirror-and-mountain/aeris-worker/internal/sites"
)

var slugPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,40}$`)

func main() {
	data := flag.String("data-dir", "", "development worker data directory")
	templates := flag.String("templates-dir", "", "worker environment template source (shared/ and apps/)")
	check := flag.Bool("check", false, "check whether the worker can be reset")
	force := flag.Bool("force", false, "allow removal of retained local Cloudflare connector state")
	flag.Parse()
	if flag.NArg() != 0 || *data == "" || *templates == "" {
		fmt.Fprintln(os.Stderr, "Usage: aeris-dev-reset --data-dir PATH --templates-dir PATH [--check] [--force]")
		os.Exit(2)
	}
	if err := reset(*data, *templates, *check, *force); err != nil {
		fmt.Fprintln(os.Stderr, "Native worker reset:", err)
		os.Exit(1)
	}
}

func reset(data, templates string, check, force bool) error {
	root, err := filepath.Abs(data)
	if err != nil {
		return err
	}
	if filepath.Base(root) != "data" || filepath.Base(filepath.Dir(root)) != "local" ||
		filepath.Base(filepath.Dir(filepath.Dir(root))) != ".devcontainer" {
		return errors.New("data directory must be .devcontainer/local/data")
	}
	for _, path := range []string{filepath.Dir(filepath.Dir(root)), filepath.Dir(root), root} {
		info, err := os.Lstat(path)
		if err != nil {
			return fmt.Errorf("inspect native worker data path: %w", err)
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return errors.New("devcontainer state paths must be real directories")
		}
	}
	lock, err := sites.AcquireWorkerDataLock(root)
	if err != nil {
		return err
	}
	defer lock.Close()
	for _, name := range []string{".cloudflare-connector.json", ".cloudflare-token"} {
		if _, err := os.Lstat(filepath.Join(root, name)); err == nil {
			if !force {
				return errors.New("remove the managed Cloudflare connector through the portal before resetting")
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if err := inspectSites(root); err != nil {
		return err
	}
	if check {
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	for _, name := range []string{"AERIS_HOST_CPU_MILLIS", "AERIS_HOST_MEMORY_MB"} {
		if err := os.Unsetenv(name); err != nil {
			return fmt.Errorf("clear %s for maintenance: %w", name, err)
		}
	}
	if err := func() (result error) {
		manager, err := sites.NewManagerWithWorkerDataLock(ctx, root, templates, "docker", lock)
		if err != nil {
			return err
		}
		defer func() { result = errors.Join(result, manager.Close()) }()
		all, err := manager.List()
		if err != nil {
			return err
		}
		// Children must be removed before their root site.
		for _, children := range []bool{true, false} {
			for _, site := range all {
				if (site.SourceSiteSlug != "") == children {
					if err := manager.Purge(site.Slug, site.Slug); err != nil {
						return fmt.Errorf("delete %s: %w", site.Slug, err)
					}
				}
			}
		}
		return nil
	}(); err != nil {
		return err
	}
	lock, err = sites.AcquireWorkerDataLock(root)
	if err != nil {
		return err
	}
	defer lock.Close()
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Name() == ".worker.lock" {
			continue
		}
		if err := os.RemoveAll(filepath.Join(root, entry.Name())); err != nil {
			return fmt.Errorf("remove native worker state %s: %w", entry.Name(), err)
		}
	}
	return nil
}

func inspectSites(root string) error {
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	parents := make(map[string]string)
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), ".") && entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("worker data entry %s must not be a symlink", entry.Name())
		}
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		if !slugPattern.MatchString(entry.Name()) {
			return fmt.Errorf("unrecognized worker data directory %s", entry.Name())
		}
		metadata := filepath.Join(root, entry.Name(), "site.json")
		info, err := os.Lstat(metadata)
		if err != nil || !info.Mode().IsRegular() {
			return fmt.Errorf("site %s metadata is missing or unsafe", entry.Name())
		}
		data, err := os.ReadFile(metadata)
		if err != nil {
			return err
		}
		var site struct {
			Slug           string `json:"slug"`
			Project        string `json:"project"`
			Source         string `json:"source_site_slug"`
			Status         string `json:"status"`
			ManagedIngress bool   `json:"managed_ingress"`
		}
		if err := json.Unmarshal(data, &site); err != nil {
			return fmt.Errorf("decode site %s metadata: %w", entry.Name(), err)
		}
		suffix := strings.TrimPrefix(site.Project, "aeris-"+entry.Name()+"-")
		if site.Slug != entry.Name() || suffix == site.Project || len(suffix) != 12 || strings.Trim(suffix, "0123456789abcdef") != "" {
			return fmt.Errorf("site %s has invalid project metadata", entry.Name())
		}
		if site.ManagedIngress {
			return fmt.Errorf("remove managed ingress for %s before resetting", site.Slug)
		}
		if site.Status == "provisioning" || site.Status == "operating" || site.Status == "purging" {
			return fmt.Errorf("site %s has an unfinished operation", site.Slug)
		}
		parents[site.Slug] = site.Source
	}
	for slug, parent := range parents {
		if parent != "" {
			rootParent, ok := parents[parent]
			if !ok || rootParent != "" || parent == slug {
				return fmt.Errorf("site %s has an invalid root site", slug)
			}
		}
	}
	return nil
}
