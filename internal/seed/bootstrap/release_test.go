package bootstrap

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/muniperez/munibot/internal/seed"
)

// fakeRelease serves a synthetic GitHub release by URL, following no
// network. Missing assets return 404.
type fakeRelease struct {
	mu       sync.Mutex
	assets   map[string]string
	requests []string
}

func publishedRelease(tag string) *fakeRelease {
	base := fmt.Sprintf(releaseDownloadURL, tag)
	return &fakeRelease{assets: map[string]string{
		fmt.Sprintf(installScriptURL, tag):         installerBody,
		base + "/checksums.txt":                    checksumsBody,
		base + "/munibot_1.2.3_linux_amd64.tar.gz": "archive-amd64",
		base + "/munibot_1.2.3_linux_arm64.tar.gz": "archive-arm64",
	}}
}

func (f *fakeRelease) remove(suffix string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for u := range f.assets {
		if strings.HasSuffix(u, suffix) {
			delete(f.assets, u)
		}
	}
}

func (f *fakeRelease) RoundTrip(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, r.URL.String())
	body, ok := f.assets[r.URL.String()]
	status := http.StatusOK
	switch {
	case !ok:
		status, body = http.StatusNotFound, "Not Found"
	case r.Header.Get("Range") != "":
		status, body = http.StatusPartialContent, body[:1]
	}
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}, Request: r}, nil
}

func (f *fakeRelease) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

// creatingProvider stands in for a billable provider stage and counts
// create calls.
type creatingProvider struct {
	creates *int
	// failNext, when set, fails the next create without creating.
	failNext *error
}

func (creatingProvider) Name() string      { return "fake.server" }
func (creatingProvider) Phase() seed.State { return seed.StateProvisioning }
func (creatingProvider) Describe(context.Context, seed.PlanContext) (seed.StagePlan, error) {
	return seed.StagePlan{Outputs: []string{DefaultAddressOutput}}, nil
}
func (p creatingProvider) Check(ctx context.Context, sc *seed.StageContext) (bool, error) {
	if *p.creates == 0 {
		return false, nil
	}
	return true, sc.RecordOutput(ctx, DefaultAddressOutput, publicIP)
}
func (p creatingProvider) Apply(context.Context, *seed.StageContext) error {
	if p.failNext != nil && *p.failNext != nil {
		err := *p.failNext
		*p.failNext = nil
		return err
	}
	*p.creates++
	return nil
}

// newReleaseHarness replaces the harness provider with one that counts
// create calls.
func newReleaseHarness(t *testing.T) (*harness, *int) {
	t.Helper()
	hs := newHarness(t, newFakeHost())
	creates := new(int)
	stages, err := Stages(Config{
		Runner:            hs.host,
		ReleaseHTTPClient: &http.Client{Transport: hs.release},
		DeliverEnrollment: func(_ context.Context, e Enrollment) error { hs.delivered = append(hs.delivered, e); return nil },
		ProbeConsole:      func(context.Context, string) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	hs.engine, err = seed.New(seed.Config{
		Journal: hs.journal,
		Stages:  append([]seed.Stage{creatingProvider{creates, &hs.providerFail}}, stages...),
		Secrets: seed.SecretSourceFunc(func(_ context.Context, ref seed.SecretRef) (seed.Secret, error) {
			return seed.NewSecret("tskey-auth-synthetic-" + ref.Purpose), nil
		}),
		Sleep: func(context.Context, time.Duration) error { return nil },
		Retry: seed.RetryPolicy{MaxAttempts: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	return hs, creates
}

func releaseCheck(p *seed.Plan) seed.Check {
	for _, sp := range p.Stages {
		if sp.Name == StageRelease && len(sp.Checks) > 0 {
			return sp.Checks[0]
		}
	}
	return seed.Check{}
}

func TestMissingReleaseBlocksBeforeProviderCreate(t *testing.T) {
	for _, missing := range []string{"/deploy/install.sh", "/checksums.txt", "_linux_amd64.tar.gz"} {
		t.Run(missing, func(t *testing.T) {
			hs, creates := newReleaseHarness(t)
			hs.release.remove(missing)
			p, d, err := hs.engine.Plan(context.Background(), testInputs())
			if err != nil {
				t.Fatal(err)
			}
			c := releaseCheck(p)
			if c.Status != seed.CheckFailed || !c.Blocking || !strings.Contains(c.Detail, "HTTP 404") ||
				!strings.Contains(c.Detail, "v1.2.3") || !strings.Contains(c.Detail, "release.local_archive") {
				t.Fatalf("release check = %+v", c)
			}
			_, err = hs.engine.Apply(context.Background(), seed.ApplyRequest{RunID: p.RunID, Digest: string(d)})
			var blocked *seed.BlockedError
			if !errors.As(err, &blocked) {
				t.Fatalf("apply err = %v, want blocked", err)
			}
			if *creates != 0 || len(hs.host.calls) != 0 {
				t.Fatalf("provider creates = %d, host calls = %d", *creates, len(hs.host.calls))
			}
		})
	}
}

func TestReleaseRemovedAfterPlanBlocksApply(t *testing.T) {
	hs, creates := newReleaseHarness(t)
	p, d, err := hs.engine.Plan(context.Background(), testInputs())
	if err != nil {
		t.Fatal(err)
	}
	if c := releaseCheck(p); c.Status != seed.CheckPassed || !strings.Contains(c.Detail, "verified") || !strings.Contains(c.Detail, "linux/amd64") {
		t.Fatalf("release check = %+v", c)
	}
	hs.release.remove("/checksums.txt")
	_, err = hs.engine.Apply(context.Background(), seed.ApplyRequest{RunID: p.RunID, Digest: string(d)})
	var blocked *seed.BlockedError
	if !errors.As(err, &blocked) || len(blocked.Blockers) != 1 {
		t.Fatalf("apply err = %v, want the release blocker rather than a stale plan", err)
	}
	if detail := blocked.Blockers[0].Detail; !strings.Contains(detail, "HTTP 404") || !strings.Contains(detail, "v1.2.3/checksums.txt") || !strings.Contains(detail, "release.local_archive") {
		t.Fatalf("blocker detail = %q", detail)
	}
	if *creates != 0 {
		t.Fatalf("provider creates = %d", *creates)
	}
}

func TestResumeRechecksReleaseBeforeProviderMutation(t *testing.T) {
	hs, creates := newReleaseHarness(t)
	hs.providerFail = errors.New("synthetic provider outage")
	p, d, err := hs.engine.Plan(context.Background(), testInputs())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := hs.engine.Apply(context.Background(), seed.ApplyRequest{RunID: p.RunID, Digest: string(d)}); err == nil {
		t.Fatal("apply succeeded despite the provider failure")
	}
	hs.release.remove("_linux_amd64.tar.gz")
	_, err = hs.engine.Resume(context.Background(), seed.ApplyRequest{RunID: p.RunID, Digest: string(d)})
	var blocked *seed.BlockedError
	if !errors.As(err, &blocked) || !strings.Contains(blocked.Blockers[0].Detail, "HTTP 404") {
		t.Fatalf("resume err = %v, want the release blocker", err)
	}
	if *creates != 0 {
		t.Fatalf("provider creates = %d", *creates)
	}
}

func TestReleaseWithoutServerArchiveBlocks(t *testing.T) {
	hs, creates := newReleaseHarness(t)
	hs.release.remove("_linux_amd64.tar.gz")
	in := testInputs()
	var kept []string
	for line := range strings.Lines(checksumsBody) {
		if !strings.Contains(line, "amd64") {
			kept = append(kept, line)
		}
	}
	armOnly := strings.Join(kept, "")
	hs.release.assets[fmt.Sprintf(releaseDownloadURL, "v1.2.3")+"/checksums.txt"] = armOnly
	in.Settings[SettingChecksumsSHA256] = sha256Hex([]byte(armOnly))
	p, d, err := hs.engine.Plan(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if c := releaseCheck(p); c.Status != seed.CheckFailed || !strings.Contains(c.Detail, "linux/amd64") {
		t.Fatalf("release check = %+v", c)
	}
	if _, err := hs.engine.Apply(context.Background(), seed.ApplyRequest{RunID: p.RunID, Digest: string(d)}); err == nil || *creates != 0 {
		t.Fatalf("apply err = %v, creates = %d", err, *creates)
	}
}

// redirectingTransport redirects every request to a signed CDN URL and then
// fails, as a CDN outage after GitHub's redirect would.
type redirectingTransport struct{}

func (redirectingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host == "cdn.example.test" {
		return nil, errors.New("connection reset by " + r.URL.String())
	}
	h := http.Header{"Location": {"https://cdn.example.test/asset?X-Amz-Signature=secret-signature"}}
	return &http.Response{StatusCode: http.StatusFound, Header: h, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
}

func TestReleaseRequestFailureHidesRedirectURL(t *testing.T) {
	s, errs := parseSettings(testInputs())
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	_, err := verifyPublished(context.Background(), &http.Client{Transport: redirectingTransport{}}, s)
	if err == nil {
		t.Fatal("verify succeeded")
	}
	msg := err.Error()
	if strings.Contains(msg, "secret-signature") || strings.Contains(msg, "cdn.example.test") {
		t.Fatalf("error leaks the redirect target: %q", msg)
	}
	if !strings.Contains(msg, fmt.Sprintf(installScriptURL, "v1.2.3")) || !strings.Contains(msg, "request failed") {
		t.Fatalf("error = %q, want the artifact URL and a sanitized reason", msg)
	}
}

func TestReleaseDigestMismatchBlocks(t *testing.T) {
	hs, creates := newReleaseHarness(t)
	in := testInputs()
	in.Settings[SettingInstallerSHA256] = strings.Repeat("9", 64)
	p, d, err := hs.engine.Plan(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if c := releaseCheck(p); c.Status != seed.CheckFailed || !strings.Contains(c.Detail, SettingInstallerSHA256) {
		t.Fatalf("release check = %+v", c)
	}
	if _, err := hs.engine.Apply(context.Background(), seed.ApplyRequest{RunID: p.RunID, Digest: string(d)}); err == nil || *creates != 0 {
		t.Fatalf("apply err = %v, creates = %d", err, *creates)
	}
}

func TestVerifiedReleaseProceeds(t *testing.T) {
	hs, creates := newReleaseHarness(t)
	run, err := hs.apply(testInputs())
	if err != nil {
		t.Fatal(err)
	}
	if run.State != seed.StateComplete || *creates != 1 {
		t.Fatalf("state = %s, creates = %d", run.State, *creates)
	}
	if releaseCheck(run.Plan).Status != seed.CheckPassed {
		t.Fatalf("release check = %+v", releaseCheck(run.Plan))
	}
	cmd := hs.host.munibotApplyCmd
	if strings.Contains(cmd, stagingRoot) {
		t.Error("published install uses the local artifact path")
	}
	if !strings.Contains(cmd, `MUNIBOT_RELEASE_DIR="$dir" sh "$dir/install.sh"`) || strings.Contains(cmd, "SHIM") {
		t.Error("published install does not run the installer offline from the verified files")
	}
	if !strings.Contains(cmd, `dir=$(mktemp -d /run/munibot-seed/release.XXXXXX)`) || !strings.Contains(cmd, "flock -w 600 9") {
		t.Error("install does not use a private directory under the host seed lock")
	}
	lock := strings.Index(cmd, "flock -w 600 9")
	pin := strings.Index(cmd, `if [ -e /usr/local/bin/munibot ] && ! cmp -s "$dir/munibot" /usr/local/bin/munibot`)
	install := strings.Index(cmd, `sh "$dir/install.sh"`)
	if lock < 0 || pin < lock || install < pin {
		t.Error("the installed binary is not re-checked under the lock before installing")
	}
}

func TestInstallerWithoutOfflineModeBlocks(t *testing.T) {
	hs, creates := newReleaseHarness(t)
	old := "#!/bin/sh\n# installer that downloads again\n"
	hs.release.assets[fmt.Sprintf(installScriptURL, "v1.2.3")] = old
	in := testInputs()
	in.Settings[SettingInstallerSHA256] = sha256Hex([]byte(old))
	p, d, err := hs.engine.Plan(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if c := releaseCheck(p); c.Status != seed.CheckFailed || !strings.Contains(c.Detail, offlineInstallMarker) {
		t.Fatalf("release check = %+v", c)
	}
	if _, err := hs.engine.Apply(context.Background(), seed.ApplyRequest{RunID: p.RunID, Digest: string(d)}); err == nil || *creates != 0 {
		t.Fatalf("apply err = %v, creates = %d", err, *creates)
	}
}

func writeLocalRelease(t *testing.T) (archive, installer string) {
	t.Helper()
	dir := t.TempDir()
	archive = filepath.Join(dir, "munibot_1.2.3_linux_amd64.tar.gz")
	installer = filepath.Join(dir, "install.sh")
	if err := os.WriteFile(archive, []byte("synthetic local archive"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(installer, []byte("#!/bin/sh\n# local installer; reads MUNIBOT_RELEASE_DIR\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return archive, installer
}

func localInputs(t *testing.T, archive, installer string) seed.Inputs {
	t.Helper()
	set, err := LocalReleaseSettings(archive, installer)
	if err != nil {
		t.Fatal(err)
	}
	in := testInputs()
	for k, v := range set {
		in.Settings[k] = v
	}
	return in
}

func TestLocalArtifactPlanUploadAndInstall(t *testing.T) {
	archive, installer := writeLocalRelease(t)
	hs, creates := newReleaseHarness(t)
	in := localInputs(t, archive, installer)
	if in.Settings[SettingReleaseVersion] != "v1.2.3" || in.Settings[SettingArchiveSHA256] != sha256Hex([]byte("synthetic local archive")) {
		t.Fatalf("settings = %v", in.Settings)
	}
	p, d, err := hs.engine.Plan(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if c := releaseCheck(p); c.Status != seed.CheckPassed || c.Name != "local release artifacts" {
		t.Fatalf("release check = %+v", c)
	}
	// The artifact digests are part of the approved digest.
	other := localInputs(t, archive, installer)
	other.Settings[SettingArchiveSHA256] = strings.Repeat("0", 64)
	p2 := *p
	p2.Inputs = other
	if d2, _ := seed.ComputeDigest(&p2); d2 == d {
		t.Fatal("archive digest is not part of the plan digest")
	}

	run, err := hs.engine.Apply(context.Background(), seed.ApplyRequest{RunID: p.RunID, Digest: string(d)})
	if err != nil {
		t.Fatal(err)
	}
	if run.State != seed.StateComplete || *creates != 1 {
		t.Fatalf("state = %s, creates = %d", run.State, *creates)
	}
	if hs.release.count() != 0 {
		t.Errorf("local mode made %d release HTTP requests", hs.release.count())
	}
	f := hs.host
	want := map[string]string{
		"install.sh":                       "#!/bin/sh\n# local installer; reads MUNIBOT_RELEASE_DIR\n",
		"munibot_1.2.3_linux_amd64.tar.gz": "synthetic local archive",
		"checksums.txt":                    sha256Hex([]byte("synthetic local archive")) + "  munibot_1.2.3_linux_amd64.tar.gz\n",
	}
	for name, body := range want {
		if !bytes.Equal(f.staged[name], []byte(body)) {
			t.Errorf("staged %s = %q, want %q", name, f.staged[name], body)
		}
	}
	if sha256Hex(f.staged["checksums.txt"]) != in.Settings[SettingChecksumsSHA256] {
		t.Error("generated checksums.txt does not match the plan digest")
	}
	if f.stagedAtInstall != 3 {
		t.Errorf("munibot.apply ran with %d staged artifacts", f.stagedAtInstall)
	}
	for _, s := range []string{`staged='` + stagingRoot + `/v1.2.3'`, `fetch() { cp "$staged/`, `MUNIBOT_RELEASE_DIR="$dir" sh "$dir/install.sh"`} {
		if !strings.Contains(f.munibotApplyCmd, s) {
			t.Errorf("munibot.apply script lacks %q", s)
		}
	}
}

func TestLocalArtifactChangedAfterPlanBlocks(t *testing.T) {
	archive, installer := writeLocalRelease(t)
	hs, creates := newReleaseHarness(t)
	p, d, err := hs.engine.Plan(context.Background(), localInputs(t, archive, installer))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(archive, []byte("rebuilt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := hs.engine.Apply(context.Background(), seed.ApplyRequest{RunID: p.RunID, Digest: string(d)}); err == nil || *creates != 0 {
		t.Fatalf("apply err = %v, creates = %d", err, *creates)
	}
}

func TestLocalReleaseSettingsValidation(t *testing.T) {
	archive, installer := writeLocalRelease(t)
	if _, err := LocalReleaseSettings("relative.tar.gz", installer); err == nil {
		t.Error("relative archive path accepted")
	}
	bad := filepath.Join(filepath.Dir(archive), "munibot_1.2.3_darwin_amd64.tar.gz")
	if err := os.WriteFile(bad, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LocalReleaseSettings(bad, installer); err == nil {
		t.Error("non-linux archive accepted")
	}
	in := localInputs(t, archive, installer)
	in.Settings[SettingReleaseVersion] = "v1.2.4"
	if _, errs := parseSettings(in); len(errs) == 0 {
		t.Error("archive name that does not match the release tag accepted")
	}
	pub := testInputs()
	pub.Settings[SettingLocalArchive] = archive
	if _, errs := parseSettings(pub); len(errs) == 0 {
		t.Error("local archive accepted for a published release")
	}
}

func TestResumeDriftRepairRechecksRelease(t *testing.T) {
	hs, creates := newReleaseHarness(t)
	hs.host.munibotApplyExit = 4
	p, d, err := hs.engine.Plan(context.Background(), testInputs())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := hs.engine.Apply(context.Background(), seed.ApplyRequest{RunID: p.RunID, Digest: string(d)}); err == nil || *creates != 1 {
		t.Fatalf("apply err = %v, creates = %d; want a stop after the server exists", err, *creates)
	}
	// The server was deleted and the release withdrawn before resume.
	*creates = 0
	hs.host.munibotApplyExit = 0
	hs.release.remove("_linux_amd64.tar.gz")
	_, err = hs.engine.Resume(context.Background(), seed.ApplyRequest{RunID: p.RunID, Digest: string(d)})
	var blocked *seed.BlockedError
	if !errors.As(err, &blocked) {
		t.Fatalf("resume err = %v, want the release blocker", err)
	}
	if *creates != 0 {
		t.Fatalf("drift repair recreated the server: creates = %d", *creates)
	}
}

// TestChecksumEntryRuleMatchesHost runs the host verifier's awk rule and the
// preflight's Go rule on the same inputs.
func TestChecksumEntryRuleMatchesHost(t *testing.T) {
	awk, err := exec.LookPath("awk")
	if err != nil {
		t.Skip("awk not available")
	}
	const name = "munibot_1.2.3_linux_amd64.tar.gz"
	sum := strings.Repeat("a", 64)
	for _, c := range []struct {
		sums string
		ok   bool
	}{
		{sum + "  " + name + "\n", true},
		{sum + "\t" + name + "\n", true},
		{sum + " *" + name + "\n", false},
		{sum + "  " + name + " extra\n", false},
		{sum + "  " + name + "\n" + sum + "  " + name + "\n", false},
		{sum + "  other.tar.gz\n", false},
	} {
		goOK := checksumEntries([]byte(c.sums), name) == 1
		cmd := exec.Command(awk, "-v", "name="+name, checksumEntryAWK)
		cmd.Stdin = strings.NewReader(c.sums)
		hostOK := cmd.Run() == nil
		if goOK != c.ok || hostOK != c.ok {
			t.Errorf("%q: preflight %v, host %v, want %v", c.sums, goOK, hostOK, c.ok)
		}
	}
}
