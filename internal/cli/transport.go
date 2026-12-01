package cli

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
)

func apiToken() (string, error) {
	token, file := os.Getenv("AERIS_API_TOKEN"), os.Getenv("AERIS_API_TOKEN_FILE")
	if token != "" && file != "" {
		return "", errors.New("set only one of AERIS_API_TOKEN or AERIS_API_TOKEN_FILE")
	}
	if file != "" {
		data, err := os.ReadFile(file)
		if err != nil {
			return "", fmt.Errorf("read AERIS_API_TOKEN_FILE: %w", err)
		}
		token = strings.TrimRight(string(data), "\r\n")
	}
	if len(token) < 32 || strings.ContainsAny(token, " \t\r\n") {
		return "", errors.New("AERIS_API_TOKEN must contain at least 32 characters without whitespace")
	}
	return token, nil
}

func workerTransport() (*http.Transport, error) {
	config := &tls.Config{MinVersion: tls.VersionTLS12}
	if file := os.Getenv("AERIS_WORKER_CA_CERT"); file != "" {
		pem, err := os.ReadFile(file)
		if err != nil {
			return nil, fmt.Errorf("read worker CA: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, errors.New("worker CA contains no certificates")
		}
		config.RootCAs = pool
	}
	certFile, keyFile := os.Getenv("AERIS_WORKER_CLIENT_CERT"), os.Getenv("AERIS_WORKER_CLIENT_KEY")
	if certFile != "" || keyFile != "" {
		if certFile == "" || keyFile == "" {
			return nil, errors.New("configure both AERIS_WORKER_CLIENT_CERT and AERIS_WORKER_CLIENT_KEY")
		}
		certificate, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return nil, fmt.Errorf("load worker client certificate: %w", err)
		}
		config.Certificates = []tls.Certificate{certificate}
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = config
	return transport, nil
}
