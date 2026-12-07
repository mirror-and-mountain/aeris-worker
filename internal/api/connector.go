package api

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/mirror-and-mountain/aeris-worker/internal/connectors"
)

type ConnectorService interface {
	Status() connectors.Status
	Configure(string, string) (connectors.Status, error)
	Stop(string) (connectors.Status, error)
	Forget(string) (connectors.Status, error)
}

// WithConnector keeps optional native connector control behind the same private API authentication.
func WithConnector(token string, service ConnectorService, fallback http.Handler, mutationGates ...*MutationGate) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/", fallback)
	var gate *MutationGate
	if len(mutationGates) > 0 {
		gate = mutationGates[0]
	} else if gateAware, ok := fallback.(interface{ MutationGate() *MutationGate }); ok {
		gate = gateAware.MutationGate()
	}
	if gate == nil {
		gate = NewMutationGate(nil)
	}
	mux.HandleFunc("/v1/cloudflare/connector", func(w http.ResponseWriter, r *http.Request) {
		provided, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		expectedHash, providedHash := sha256.Sum256([]byte(token)), sha256.Sum256([]byte(provided))
		if !ok || token == "" || subtle.ConstantTimeCompare(expectedHash[:], providedHash[:]) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodGet {
			writeJSON(w, http.StatusOK, service.Status())
			return
		}
		if r.Method != http.MethodPut && r.Method != http.MethodDelete && r.Method != http.MethodPost {
			w.Header().Set("Allow", "GET, PUT, POST, DELETE")
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !gate.Enter() {
			http.Error(w, "Worker update in progress", http.StatusConflict)
			return
		}
		defer gate.Leave()
		var request struct {
			TunnelID string `json:"tunnel_id"`
			Token    string `json:"token,omitempty"`
		}
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 20<<10))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&request); err != nil {
			http.Error(w, "Invalid connector request", http.StatusBadRequest)
			return
		}
		if err := decoder.Decode(&struct{}{}); err != io.EOF || (r.Method != http.MethodPut && request.Token != "") {
			http.Error(w, "Invalid connector request", http.StatusBadRequest)
			return
		}
		var status connectors.Status
		var err error
		if r.Method == http.MethodPut {
			status, err = service.Configure(request.TunnelID, request.Token)
		} else if r.Method == http.MethodDelete {
			status, err = service.Stop(request.TunnelID)
		} else {
			status, err = service.Forget(request.TunnelID)
		}
		switch {
		case errors.Is(err, connectors.ErrInvalid):
			http.Error(w, "Invalid connector configuration", http.StatusBadRequest)
		case errors.Is(err, connectors.ErrConflict):
			http.Error(w, "A different managed tunnel is configured", http.StatusConflict)
		case err != nil:
			slog.Error("managed connector operation failed", "error", err)
			http.Error(w, "Managed connector operation failed; inspect the native worker.", http.StatusInternalServerError)
		default:
			writeJSON(w, http.StatusOK, status)
		}
	})
	return mux
}
