package hosts

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
	"github.com/muniperez/munibot/internal/workers"
)

// ChatOwner attributes a chat turn's sandbox. A chat run belongs to no job,
// so the owner carries only the workspace and the chat run; sandbox
// managers label it as a chat sandbox and recovery reclaims it through the
// run record.
func ChatOwner(run domain.Run) ports.ResourceOwner {
	return ports.ResourceOwner{WorkspaceID: run.WorkspaceID, RunID: run.ID}
}

// StartChat runs one chat turn's session in its own sandbox, for routes
// whose provider cannot mediate permissions on the host (headless CLIs).
// The caller (internal/orchestrator/chat) has already durably recorded run
// and reserved its chat-pool slot under the conversation lease; the run
// record is the durable launch intent recovery reconciles by owner.
//
// The sandbox uses the hosts' session template (image, restricted egress,
// limits), mounts no repository (its working directory is private
// scratch) and only the selected account's credential home, read-only. The
// route is re-verified exactly as recorded, with no substitution, and the
// worker is bound to a launcher restricted to that sandbox.
//
// Whatever StartChat returns, the caller must call ReleaseChat once the
// session is closed (or was never returned).
func (h *Hosts) StartChat(ctx context.Context, run domain.Run, req workers.StartRequest) (workers.Session, error) {
	if run.Kind != domain.RunChat || run.ID.IsZero() || run.WorkspaceID.IsZero() || !run.JobID.IsZero() || !run.SubtaskID.IsZero() {
		return nil, domain.Permanent(domain.KindInvalid, "chat_run_invalid", "chat sandbox requires a recorded jobless chat run", nil)
	}
	if h.d.Router == nil {
		return nil, precondition("chat_sandbox_unavailable", "chat sandboxes require a router")
	}
	sel, err := h.d.Router.SelectPinned(ctx, run.Selected, req.Policy)
	if err != nil {
		return nil, fmt.Errorf("verify chat route (no fallback): %w", err)
	}
	if selectedRoute(sel) != run.Selected {
		return nil, precondition("route_mismatch", "verified chat route differs from the recorded route")
	}
	spec := h.o.Sandbox
	spec.AllowedHosts = slices.Clone(spec.AllowedHosts)
	spec.Owner, spec.WorktreePath, spec.ReadOnly = ChatOwner(run), "", true
	spec.Provider, spec.CredentialRef = string(sel.Provider), string(sel.Capabilities.CredentialRef)

	end, err := h.beginLaunch(ctx, spec.Owner)
	if err != nil {
		return nil, fmt.Errorf("record chat launch intent: %w", err)
	}
	box, err := h.d.Sandboxes.CreateSandbox(ctx, spec)
	// A returned error is ambiguous (the create may have reached the engine),
	// so only success settles the intent; ConfirmStopped reconciles the rest.
	end(err == nil)
	if err != nil {
		return nil, fmt.Errorf("create chat sandbox: %w", err)
	}
	if box.ID == "" || box.Owner != spec.Owner {
		return nil, precondition("sandbox_mismatch", "chat sandbox attribution did not match intent")
	}
	w, err := h.d.Binder.Bind(ctx, sel, box)
	if err != nil {
		return nil, fmt.Errorf("bind chat worker to sandbox: %w", err)
	}
	if w == nil || w.ID() != sel.Provider {
		return nil, precondition("bind_mismatch", "sandbox binding did not return the selected worker")
	}
	req.WorkingDir = h.o.WorkingDir
	req.RepositoryScope = nil
	if err := req.Validate(); err != nil {
		return nil, err
	}
	sess, err := w.Start(ctx, req)
	if err != nil {
		if sess != nil {
			_ = sess.Close()
		}
		return nil, fmt.Errorf("start chat worker (no fallback): %w", err)
	}
	if sess == nil || sess.Events() == nil {
		return nil, precondition("session_invalid", "selected worker returned no session")
	}
	return sess, nil
}

// ReleaseChat stops and removes every sandbox attributed to the chat run.
// It returns nil only once none remains; otherwise the caller keeps the run
// open and its slot held for recovery. It is idempotent.
func (h *Hosts) ReleaseChat(ctx context.Context, run domain.Run) error {
	if run.ID.IsZero() || run.WorkspaceID.IsZero() || !run.JobID.IsZero() {
		return domain.Permanent(domain.KindInvalid, "chat_run_invalid", "chat release requires a jobless chat run", nil)
	}
	if h.chatInflight(ChatOwner(run)) {
		return errLaunchUnsettled("a chat sandbox creation is in flight")
	}
	owner := ChatOwner(run)
	match := func(o ports.ResourceOwner) bool { return o == owner }
	// Confirm the stop first: an unsettled launch intent means a sandbox
	// may still appear, so the run must stay open for recovery.
	if err := h.Sessions().ConfirmStopped(ctx, run); err != nil {
		return err
	}
	boxes, err := h.attributed(ctx, match)
	if err != nil {
		return err
	}
	var errs []error
	for _, b := range boxes {
		if err := h.d.Sandboxes.RemoveSandbox(ctx, b.ID); err != nil && !errors.Is(err, domain.ErrNotFound) {
			errs = append(errs, fmt.Errorf("remove chat sandbox: %w", err))
		}
	}
	return errors.Join(errs...)
}

// chatKey identifies a chat run in the launch registry.
func chatKey(o ports.ResourceOwner) jobKey { return jobKey{ws: o.WorkspaceID, run: o.RunID} }

// chatInflight reports whether a chat sandbox creation is in flight.
func (h *Hosts) chatInflight(o ports.ResourceOwner) bool {
	inflight, _ := h.launchStateKey(chatKey(o))
	return inflight > 0
}
