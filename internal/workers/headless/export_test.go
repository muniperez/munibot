package headless

import (
	"context"
	"time"
)

// SetSessionTimer replaces how a session timeout is armed, so a test can fire
// it deterministically instead of racing a real clock.
func (w *Worker) SetSessionTimer(f func(parent context.Context, d time.Duration, cause error) (context.Context, context.CancelFunc)) {
	w.sessionTimer = f
}
