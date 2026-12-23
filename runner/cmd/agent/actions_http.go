package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"github.com/nudgebee/nudgebee-agent/pkg/relay"
)

// actionsPath runs one action over HTTP, without the relay.
const actionsPath = "/api/actions"

// registerActionsEndpoint serves actionsPath when enabled. It is off by
// default (HTTP_ACTIONS_ENABLED): the listener has no authentication, so
// anything that reaches the runner's Service could run the actions that need
// no relay signature. The backend sends its actions through the relay.
func registerActionsEndpoint(
	mux *http.ServeMux, enabled bool, logger *slog.Logger,
	handle func(ctx context.Context, msg []byte, send relay.SendFunc),
) {
	if !enabled {
		return
	}
	logger.Warn("actions over HTTP enabled: requests are not authenticated", "path", actionsPath)
	mux.HandleFunc(actionsPath, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20) // cap request body at 1 MiB
		var body relay.ActionRequestBody
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
				return
			}
			http.Error(w, "invalid JSON: "+err.Error(), http.StatusBadRequest)
			return
		}
		msg, _ := json.Marshal(relay.ExternalActionRequest{Body: body, RequestID: "http-direct"})
		var resp *relay.Response
		handle(r.Context(), msg, func(res *relay.Response) error { resp = res; return nil })
		if resp == nil {
			http.Error(w, "no response", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.StatusCode)
		_ = json.NewEncoder(w).Encode(resp)
	})
}
