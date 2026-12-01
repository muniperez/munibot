//go:build !unix

package workers

import "context"

func (LocalLauncher) Start(context.Context, LaunchRequest) (Process, error) {
	return nil, &Error{Kind: ErrCapabilityUnsupported, Diagnostic: "local process-group launcher requires Unix"}
}
