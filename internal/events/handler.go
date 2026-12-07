package events

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"task-manager-api/internal/auth"
	"task-manager-api/internal/httputil"
)

const pingInterval = 25 * time.Second // proxies drop connections that stay silent for ~60s

// HandleStream keeps the response open and writes events as they happen.
// It must be mounted outside middlewares that wrap the ResponseWriter or add timeouts.
func (b *Broker) HandleStream(w http.ResponseWriter, r *http.Request) {
	userID, ok := auth.UserIDFromContext(r.Context())
	if !ok {
		httputil.WriteError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	// The server's Read/WriteTimeout are for normal requests; lift them for this connection only.
	// Without the read one, Go cancels r.Context() once ReadTimeout passes.
	rc := http.NewResponseController(w)
	if err := rc.SetWriteDeadline(time.Time{}); err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "streaming not supported")
		return
	}
	_ = rc.SetReadDeadline(time.Time{})

	events, unsubscribe := b.Subscribe(userID)
	defer unsubscribe()

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no") // tells nginx not to buffer the stream
	w.WriteHeader(http.StatusOK)
	fmt.Fprint(w, ": connected\n\n")

	ping := time.NewTicker(pingInterval)
	defer ping.Stop()

	for {
		if err := rc.Flush(); err != nil {
			return // client is gone
		}
		select {
		case <-r.Context().Done(): // tab closed or network dropped
			return
		case <-b.done:
			return
		case e := <-events:
			data, err := json.Marshal(e.Data)
			if err != nil {
				continue
			}
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", e.Name, data)
		case <-ping.C:
			fmt.Fprint(w, ": ping\n\n") // a comment line: keeps the connection alive, the client ignores it
		}
	}
}
