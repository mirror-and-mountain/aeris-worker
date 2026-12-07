package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/mirror-and-mountain/aeris-worker/internal/sites"
)

const previousIdentitySuffix = ".previous-identity"

var identityFiles = []string{"worker.crt", "worker.key", "ca.crt", "token"}

type identityRenewal struct {
	Kind             string `json:"kind"`
	Version          int    `json:"version"`
	ID               string `json:"id"`
	WorkerURL        string `json:"worker_url"`
	PreviousCASHA256 string `json:"previous_ca_sha256"`
	ExpiresAt        string `json:"expires_at"`
	ServerCert       string `json:"server_cert"`
	ServerKey        string `json:"server_key"`
	CACert           string `json:"ca_cert"`
}

func runRenewIdentity(ctx context.Context, args []string, input io.Reader, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("renew-identity", flag.ContinueOnError)
	flags.SetOutput(stderr)
	bundlePath := flags.String("bundle", "", "private JSON renewal downloaded from the portal")
	expectedSHA := flags.String("sha256", "", "SHA256 copied from the trusted portal")
	credentials := flags.String("credentials-dir", "", "foreground worker's absolute private credentials directory")
	data := flags.String("data-dir", "", "foreground worker's absolute existing data directory")
	listen := flags.String("listen", "", "foreground worker's configured API listen address")
	rollback := flags.Bool("rollback", false, "swap back to the retained previous identity")
	finalize := flags.Bool("finalize", false, "delete previous identity files after portal activation")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	actions := 0
	for _, selected := range []bool{*bundlePath != "", *rollback, *finalize} {
		if selected {
			actions++
		}
	}
	if flags.NArg() != 0 || actions != 1 || (*bundlePath == "" && *expectedSHA != "") {
		fmt.Fprintln(stderr, "Error: choose --bundle FILE --sha256 HASH, --rollback, or --finalize.")
		return 2
	}
	foreground := *credentials != "" || *data != "" || *listen != ""
	if foreground {
		if !filepath.IsAbs(*credentials) || !filepath.IsAbs(*data) || validateListenAddress(*listen) != nil {
			fmt.Fprintln(stderr, "Error: foreground renewal requires absolute --credentials-dir and --data-dir, and a valid --listen address.")
			return 2
		}
	} else {
		paths, config, err := loadInstallation()
		if err != nil {
			fmt.Fprintf(stderr, "Error: %v\n", err)
			return 1
		}
		if err := requireRoot("renew-identity"); err != nil {
			fmt.Fprintf(stderr, "Error: %v\n", err)
			return 1
		}
		running, err := installedServiceRunning(ctx, paths)
		if err != nil || running {
			fmt.Fprintf(stderr, "Error: stop the installed worker service before identity maintenance (running=%t, check=%v).\n", running, err)
			return 1
		}
		*credentials, *data, *listen = config.CredentialsDir, config.DataDir, config.Listen
	}
	_, currentErr := os.Lstat(*credentials)
	recoverMissing := *rollback && os.IsNotExist(currentErr)
	checkPath := *credentials
	if recoverMissing {
		checkPath += previousIdentitySuffix
	}
	if err := checkIdentityDirectory(checkPath); err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		return 1
	}
	if err := applicationDirectory(*data); err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		return 1
	}
	lease, err := sites.AcquireWorkerDataLock(*data)
	if err != nil {
		fmt.Fprintf(stderr, "Error: stop the API process before identity maintenance: %v\n", err)
		return 1
	}
	defer lease.Close()
	action := "renew identity " + *credentials
	if *rollback {
		action = "rollback identity " + *credentials
	}
	if *finalize {
		action = "finalize identity " + *credentials
	}
	if !confirm(input, stdout, "Type '"+action+"' to continue: ", action) {
		fmt.Fprintln(stderr, "Identity maintenance cancelled.")
		return 1
	}
	switch {
	case *rollback:
		if recoverMissing {
			err = os.Rename(*credentials+previousIdentitySuffix, *credentials)
		} else {
			err = swapIdentityDirectories(*credentials)
		}
	case *finalize:
		err = removeIdentityDirectory(*credentials + previousIdentitySuffix)
	default:
		var bundle identityRenewal
		bundle, err = readIdentityRenewal(*bundlePath, *expectedSHA, *credentials)
		if err == nil {
			err = applyIdentityRenewal(*credentials, bundle, os.Rename)
		}
	}
	if err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		return 1
	}
	if *finalize {
		fmt.Fprintf(stdout, "Previous identity files removed. Restart the same worker API on %s.\n", *listen)
	} else {
		fmt.Fprintf(stdout, "Identity maintenance completed. Start the same worker API on %s and verify its identity in the portal before finalizing rollback files.\n", *listen)
	}
	return 0
}

func readIdentityRenewal(path, expectedSHA, credentials string) (identityRenewal, error) {
	var bundle identityRenewal
	if len(expectedSHA) != sha256.Size*2 {
		return bundle, errors.New("--sha256 must be the 64-character hash from the trusted portal")
	}
	if _, err := hex.DecodeString(expectedSHA); err != nil {
		return bundle, errors.New("--sha256 is not valid hexadecimal")
	}
	info, err := os.Lstat(path)
	if err != nil {
		return bundle, fmt.Errorf("inspect renewal bundle: %w", err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > 64*1024 {
		return bundle, errors.New("renewal bundle must be a regular private file (chmod 600), at most 64 KiB")
	}
	file, err := os.Open(path)
	if err != nil {
		return bundle, err
	}
	defer file.Close()
	contents, err := io.ReadAll(io.LimitReader(file, 64*1024+1))
	if err != nil {
		return bundle, fmt.Errorf("read renewal bundle: %w", err)
	}
	actual := sha256.Sum256(contents)
	if len(contents) > 64*1024 || !strings.EqualFold(hex.EncodeToString(actual[:]), expectedSHA) {
		return bundle, errors.New("renewal bundle SHA256 does not match the trusted portal")
	}
	decoder := json.NewDecoder(bytes.NewReader(contents))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&bundle); err != nil {
		return bundle, fmt.Errorf("invalid renewal bundle: %w", err)
	}
	if decoder.Decode(new(any)) != io.EOF {
		return bundle, errors.New("renewal bundle has trailing content")
	}
	expires, err := time.Parse(time.RFC3339, bundle.ExpiresAt)
	if err != nil || !time.Now().Before(expires) || expires.After(time.Now().Add(25*time.Hour)) {
		return bundle, errors.New("renewal bundle is expired or has an invalid expiry")
	}
	endpoint, err := url.Parse(bundle.WorkerURL)
	if err != nil || endpoint.Scheme != "https" || endpoint.Hostname() == "" || endpoint.User != nil ||
		endpoint.RawQuery != "" || endpoint.Fragment != "" || bundle.Kind != "aeris-worker-identity-renewal" || bundle.Version != 1 || bundle.ID == "" {
		return bundle, errors.New("renewal bundle has an invalid identity or HTTPS endpoint")
	}
	oldCA, err := os.ReadFile(filepath.Join(credentials, "ca.crt"))
	if err != nil {
		return bundle, fmt.Errorf("read current CA: %w", err)
	}
	oldHash := sha256.Sum256(oldCA)
	if hex.EncodeToString(oldHash[:]) != bundle.PreviousCASHA256 {
		return bundle, errors.New("bundle does not belong to this worker's current CA; no credentials changed")
	}
	oldRoots, err := parseCertificatePEM(oldCA, "current CA")
	if err != nil || len(oldRoots) != 1 || !oldRoots[0].IsCA {
		return bundle, errors.New("current worker requires one valid CA certificate")
	}
	oldCertPEM, err := os.ReadFile(filepath.Join(credentials, "worker.crt"))
	if err != nil {
		return bundle, err
	}
	oldCerts, err := parseCertificatePEM(oldCertPEM, "current worker certificate")
	if err != nil || len(oldCerts) == 0 || oldCerts[0].VerifyHostname(endpoint.Hostname()) != nil {
		return bundle, errors.New("renewal endpoint does not match the current worker certificate")
	}
	// Deliberately do not verify the old certificate's validity period: expired identities must be renewable offline.
	pair, err := tls.X509KeyPair([]byte(bundle.ServerCert), []byte(bundle.ServerKey))
	if err != nil {
		return bundle, errors.New("renewed certificate and private key do not match")
	}
	cert, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return bundle, err
	}
	roots := x509.NewCertPool()
	cas, err := parseCertificatePEM([]byte(bundle.CACert), "renewed CA")
	if err != nil || len(cas) != 1 || !cas[0].IsCA || cas[0].CheckSignatureFrom(cas[0]) != nil {
		return bundle, errors.New("renewal requires one valid self-signed CA")
	}
	if bytes.Equal(cas[0].Raw, oldRoots[0].Raw) {
		return bundle, errors.New("renewal must replace the old CA")
	}
	roots.AddCert(cas[0])
	if _, err := cert.Verify(x509.VerifyOptions{Roots: roots, DNSName: endpoint.Hostname(), KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}); err != nil {
		return bundle, fmt.Errorf("renewed server identity is invalid: %w", err)
	}
	return bundle, nil
}

func checkIdentityDirectory(path string) error {
	if err := applicationDirectory(path); err != nil {
		return err
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm()&0077 != 0 {
		return fmt.Errorf("credentials directory %s must have mode 700", path)
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return err
	}
	if len(entries) != len(identityFiles) {
		return fmt.Errorf("credentials directory %s must contain exactly worker.crt, worker.key, ca.crt and token", path)
	}
	for _, name := range identityFiles {
		info, err := os.Lstat(filepath.Join(path, name))
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > 64*1024 {
			return fmt.Errorf("credential %s must be a regular private file, at most 64 KiB", name)
		}
	}
	return nil
}

func applyIdentityRenewal(credentials string, bundle identityRenewal, rename func(string, string) error) (result error) {
	if err := checkIdentityDirectory(credentials); err != nil {
		return err
	}
	previous := credentials + previousIdentitySuffix
	if _, err := os.Lstat(previous); !os.IsNotExist(err) {
		return errors.New("previous identity already exists or cannot be inspected; finish or roll back the previous renewal first")
	}
	token, err := os.ReadFile(filepath.Join(credentials, "token"))
	if err != nil {
		return err
	}
	stage, err := os.MkdirTemp(filepath.Dir(credentials), ".identity-renewal-")
	if err != nil {
		return err
	}
	defer func() {
		// Only these four private files can be created in this uniquely reserved directory.
		for _, name := range identityFiles {
			if err := os.Remove(filepath.Join(stage, name)); err != nil && !os.IsNotExist(err) {
				result = errors.Join(result, fmt.Errorf("remove private staging credential %s: %w", filepath.Join(stage, name), err))
			}
		}
		if err := os.Remove(stage); err != nil && !os.IsNotExist(err) {
			result = errors.Join(result, fmt.Errorf("remove private staging directory %s: %w", stage, err))
		}
	}()
	values := map[string][]byte{"worker.crt": []byte(bundle.ServerCert), "worker.key": []byte(bundle.ServerKey), "ca.crt": []byte(bundle.CACert), "token": token}
	for _, name := range identityFiles {
		if err := os.WriteFile(filepath.Join(stage, name), values[name], 0600); err != nil {
			return err
		}
	}
	if err := rename(credentials, previous); err != nil {
		return fmt.Errorf("retain current identity: %w", err)
	}
	if err := rename(stage, credentials); err != nil {
		if restoreErr := rename(previous, credentials); restoreErr != nil {
			return fmt.Errorf("install failed (%v), rollback failed (%v); retained credentials at %s", err, restoreErr, previous)
		}
		return fmt.Errorf("install failed; previous identity restored: %w", err)
	}
	return nil
}

func swapIdentityDirectories(credentials string) error {
	previous := credentials + previousIdentitySuffix
	if err := checkIdentityDirectory(credentials); err != nil {
		return err
	}
	if err := checkIdentityDirectory(previous); err != nil {
		return err
	}
	temporary, err := os.MkdirTemp(filepath.Dir(credentials), ".identity-swap-")
	if err != nil {
		return err
	}
	if err := os.Remove(temporary); err != nil {
		return err
	}
	if err := os.Rename(credentials, temporary); err != nil {
		return err
	}
	if err := os.Rename(previous, credentials); err != nil {
		return errors.Join(err, os.Rename(temporary, credentials))
	}
	if err := os.Rename(temporary, previous); err != nil {
		return fmt.Errorf("previous identity restored but renewed rollback files remain at %s: %w", temporary, err)
	}
	return nil
}

func removeIdentityDirectory(path string) error {
	if err := checkIdentityDirectory(path); err != nil {
		return err
	}
	for _, name := range identityFiles {
		if err := os.Remove(filepath.Join(path, name)); err != nil {
			return err
		}
	}
	return os.Remove(path)
}
