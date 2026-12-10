package transport

import (
	"context"
	"errors"
	"log"
	"net/http"
	"time"

	"github.com/gorilla/websocket"
)

// SyncAccessPolicy authorizes sync traffic for an authenticated account. A zero
// deadline allows the connection for its lifetime. At any other deadline the
// handler checks the policy again before accepting further work.
type SyncAccessPolicy func(ctx context.Context, uid string) (validUntil time.Time, err error)

// SyncAccessDenied reports a policy denial. Code is a short machine-readable
// identifier used in both HTTP responses and WebSocket close reasons.
type SyncAccessDenied struct {
	Code       string
	Message    string
	HTTPStatus int
}

func (e *SyncAccessDenied) Error() string { return e.Message }

func writeSyncAccessError(w http.ResponseWriter, err error) {
	w.Header().Set("Cache-Control", "no-store")
	var denied *SyncAccessDenied
	if errors.As(err, &denied) {
		status := denied.HTTPStatus
		if status < 400 || status >= 500 {
			status = http.StatusForbidden
		}
		writeJSON(w, status, map[string]string{"error": denied.Message, "code": denied.Code})
		return
	}
	log.Printf("[Sync] access check failed: %v", err)
	writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Sync access check unavailable"})
}

type syncAccessLease struct {
	validUntil time.Time
	timer      *time.Timer
	wakeup     <-chan time.Time
}

func (l *syncAccessLease) stop() {
	if l.timer != nil {
		l.timer.Stop()
	}
	l.wakeup = nil
}

func (l *syncAccessLease) expired() bool {
	return !l.validUntil.IsZero() && !time.Now().Before(l.validUntil)
}

func (l *syncAccessLease) refresh(ctx context.Context, policy SyncAccessPolicy, uid string, peer *webSocketConnection) bool {
	if policy == nil {
		return true
	}
	validUntil, err := policy(ctx, uid)
	if err != nil {
		code, reason := websocket.CloseTryAgainLater, "Sync access check unavailable"
		var denied *SyncAccessDenied
		if errors.As(err, &denied) {
			code, reason = websocket.ClosePolicyViolation, denied.Code
		} else {
			log.Printf("[Sync] access check failed: %v", err)
		}
		// Control writes are bounded and safe alongside an in-progress broadcast.
		_ = peer.conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, reason), time.Now().Add(time.Second))
		return false
	}
	l.stop()
	l.validUntil = validUntil
	if !validUntil.IsZero() {
		l.timer = time.NewTimer(time.Until(validUntil))
		l.wakeup = l.timer.C
	}
	return true
}
