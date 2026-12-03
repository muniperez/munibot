package bootstrap

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/muniperez/munibot/internal/seed"
)

// releaseArches are the linux architectures the release packaging builds
// (.goreleaser.yaml).
var releaseArches = []string{"amd64", "arm64"}

// localArchivePattern matches the GoReleaser linux archive name.
var localArchivePattern = regexp.MustCompile(`^munibot_([0-9A-Za-z.+-]+)_linux_(amd64|arm64)\.tar\.gz$`)

// stagingRoot holds uploaded local artifacts on the host, one directory per
// release tag. It survives reboots so resume can reuse it.
const stagingRoot = "/var/lib/munibot-seed/artifacts"

// offlineInstallMarker is the environment variable deploy/install.sh reads
// to install from a directory of verified files instead of downloading. The
// munibot stage installs that way in both release modes.
const offlineInstallMarker = "MUNIBOT_RELEASE_DIR"

// seedLockShell creates the root-only /run/munibot-seed and takes the host
// lock that serializes artifact uploads and installs across seed runs. The
// lock is held until the script exits.
const seedLockShell = `install -d -o root -g root -m 0700 /run/munibot-seed
exec 9>/run/munibot-seed/lock
flock -w 600 9 || { echo "another munibot seed run holds /run/munibot-seed/lock on this host; resume after it finishes" >&2; exit 1; }`

const (
	maxSmallAsset = 1 << 20
	// maxLocalInstaller bounds the installer read during planning.
	maxLocalInstaller = 1 << 20
)

func stagingDir(s settings) string { return stagingRoot + "/" + s.release }

func archiveName(release, arch string) string {
	return "munibot_" + strings.TrimPrefix(release, "v") + "_linux_" + arch + ".tar.gz"
}

// localChecksums is the checksums.txt seed generates for a local archive,
// in the sha256sum format the release packaging uses.
func localChecksums(archiveSHA, name string) []byte {
	return fmt.Appendf(nil, "%s  %s\n", archiveSHA, name)
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func hashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// LocalReleaseSettings hashes a locally built linux release archive
// (GoReleaser layout, munibot_<version>_linux_<arch>.tar.gz) and the
// deploy/install.sh to run, and returns the plan settings for local artifact
// mode: the release source, both paths, the release tag derived from the
// archive name, and the SHA-256 digests of the archive, the installer, and
// the checksums.txt seed generates for the archive. Both paths must be
// absolute.
func LocalReleaseSettings(archivePath, installerPath string) (map[string]string, error) {
	if !filepath.IsAbs(archivePath) || !filepath.IsAbs(installerPath) {
		return nil, errors.New("local release archive and installer paths must be absolute")
	}
	name := filepath.Base(archivePath)
	m := localArchivePattern.FindStringSubmatch(name)
	if m == nil {
		return nil, fmt.Errorf("local release archive %s must be a GoReleaser linux archive named munibot_<version>_linux_<amd64|arm64>.tar.gz", archivePath)
	}
	archiveSHA, err := hashFile(archivePath)
	if err != nil {
		return nil, fmt.Errorf("read local release archive: %w", err)
	}
	installerSHA, err := hashFile(installerPath)
	if err != nil {
		return nil, fmt.Errorf("read local installer: %w", err)
	}
	return map[string]string{
		SettingReleaseSource:   ReleaseSourceLocal,
		SettingReleaseVersion:  "v" + m[1],
		SettingLocalArchive:    archivePath,
		SettingLocalInstaller:  installerPath,
		SettingArchiveSHA256:   archiveSHA,
		SettingInstallerSHA256: installerSHA,
		SettingChecksumsSHA256: sha256Hex(localChecksums(archiveSHA, name)),
	}, nil
}

// parseReleaseSource validates the release source settings into s.
func parseReleaseSource(in seed.Inputs, s *settings) []error {
	var errs []error
	if !slices.Contains(releaseArches, s.serverArch) {
		errs = append(errs, fmt.Errorf("settings.%s must be the selected server type's architecture, %s; got %q", SettingServerArch, strings.Join(releaseArches, " or "), s.serverArch))
	}
	local := []string{SettingLocalArchive, SettingLocalInstaller, SettingArchiveSHA256}
	switch s.source {
	case "", ReleaseSourcePublished:
		s.source = ReleaseSourcePublished
		for _, k := range local {
			if in.Settings[k] != "" {
				errs = append(errs, fmt.Errorf("settings.%s applies only when settings.%s is %q", k, SettingReleaseSource, ReleaseSourceLocal))
			}
		}
		return errs
	case ReleaseSourceLocal:
	default:
		return append(errs, fmt.Errorf("settings.%s must be %q or %q, got %q", SettingReleaseSource, ReleaseSourcePublished, ReleaseSourceLocal, s.source))
	}
	s.localArchive = in.Settings[SettingLocalArchive]
	s.localInstaller = in.Settings[SettingLocalInstaller]
	s.archiveSHA = in.Settings[SettingArchiveSHA256]
	if !filepath.IsAbs(s.localInstaller) {
		errs = append(errs, fmt.Errorf("settings.%s must be the absolute path of deploy/install.sh", SettingLocalInstaller))
	}
	s.archiveName = filepath.Base(s.localArchive)
	m := localArchivePattern.FindStringSubmatch(s.archiveName)
	switch {
	case !filepath.IsAbs(s.localArchive) || m == nil:
		errs = append(errs, fmt.Errorf("settings.%s must be the absolute path of a linux archive named munibot_<version>_linux_<amd64|arm64>.tar.gz", SettingLocalArchive))
	case "v"+m[1] != s.release:
		errs = append(errs, fmt.Errorf("settings.%s %s does not match the release tag %s", SettingLocalArchive, s.archiveName, s.release))
	case s.serverArch != "" && m[2] != s.serverArch:
		errs = append(errs, fmt.Errorf("settings.%s %s is for linux/%s, but the selected server type is %s; build the linux/%s archive or pick a matching server type", SettingLocalArchive, s.archiveName, m[2], s.serverArch, s.serverArch))
	default:
		s.localArch = m[2]
	}
	if !sha256Pattern.MatchString(s.archiveSHA) {
		errs = append(errs, fmt.Errorf("settings.%s must be the 64-character lowercase hex SHA-256 of the local archive", SettingArchiveSHA256))
	} else if sha256Pattern.MatchString(s.checksumsSHA) && sha256Hex(localChecksums(s.archiveSHA, s.archiveName)) != s.checksumsSHA {
		errs = append(errs, fmt.Errorf("settings.%s does not match the checksums file generated for the local archive", SettingChecksumsSHA256))
	}
	return errs
}

// localFetchShell, in local artifact mode, replaces the munibot stage's
// downloads with copies from the staged upload. It is empty for published
// releases.
func localFetchShell(s settings) string {
	if s.source != ReleaseSourceLocal {
		return ""
	}
	return strings.Join([]string{
		`staged=` + shellQuote(stagingDir(s)),
		`fetch() { cp "$staged/${2##*/}" "$2" || { echo "local release artifact ${2##*/} is not staged in $staged (host architecture $arch, local archive ` + s.archiveName + `); resume from ` + StageRelease + `" >&2; exit 4; }; }`,
	}, "\n")
}

// releaseStage verifies the release artifacts before any provider mutation
// and, in local artifact mode, uploads them to the host.
//
// Its Describe is the preflight: with a published release it checks that the
// installer, checksums.txt, and linux archives are reachable and that the
// installer and checksums match the approved digests; in local mode it
// checks the local files against the plan digests. The engine re-runs
// Describe before approval, so a release that is missing or has changed
// blocks apply before the provider stages run.
type releaseStageT struct{ *stage }

func releaseStage(cfg *Config) seed.Stage {
	st := &releaseStageT{}
	st.stage = &stage{
		cfg: cfg, name: StageRelease, phase: seed.StateConfiguring,
		check: st.checkHost,
		apply: st.upload,
	}
	return st
}

func (st *releaseStageT) Describe(ctx context.Context, pc seed.PlanContext) (seed.StagePlan, error) {
	s, errs := parseSettings(pc.Inputs)
	sp := seed.StagePlan{Name: st.name, Phase: st.phase}
	if len(errs) > 0 {
		sp.Summary = "Verify the pinned MuniBot release artifacts"
		sp.Checks = []seed.Check{{Name: "release artifacts", Status: seed.CheckFailed, Blocking: true,
			Detail: "not checked: the bootstrap settings are invalid"}}
		return sp, nil
	}
	if s.source == ReleaseSourceLocal {
		sp.Summary = fmt.Sprintf("Upload the local MuniBot %s artifacts over the bootstrap SSH channel to %s and verify them on the host: %s (SHA-256 %s), install.sh from %s (SHA-256 %s), and a generated checksums.txt (SHA-256 %s). %s installs from them instead of downloading.",
			s.release, stagingDir(s), s.localArchive, s.archiveSHA, s.localInstaller, s.installerSHA, s.checksumsSHA, StageMuniBot)
		sp.Checks = []seed.Check{checkResult("local release artifacts", verifyLocal(s), true)}
		sp.Warnings = []string{
			fmt.Sprintf("Local artifact mode installs an unpublished build for validation. The server must be linux/%s to match the archive.", s.localArch),
		}
		sp.Compensation = "None needed; uploads are verified by digest and resume re-uploads anything missing."
		return sp, nil
	}
	sp.Summary = fmt.Sprintf("Before any provider mutation, verify that MuniBot %s is published: deploy/install.sh at %s and checksums.txt at %s must be reachable and match the approved digests, and %s for the linux/%s server type must be listed and reachable. Re-checked when apply starts and before a resumed provider mutation.",
		s.release, fmt.Sprintf(installScriptURL, s.release), fmt.Sprintf(releaseDownloadURL, s.release)+"/checksums.txt", archiveName(s.release, s.serverArch), s.serverArch)
	detail, err := verifyPublished(ctx, st.cfg.ReleaseHTTPClient, s)
	if err != nil {
		if ctx.Err() != nil {
			return sp, ctx.Err()
		}
		sp.Checks = []seed.Check{{Name: "release availability", Status: seed.CheckFailed, Blocking: true, Detail: err.Error()}}
		return sp, nil
	}
	sp.Checks = []seed.Check{{Name: "release availability", Status: seed.CheckPassed, Detail: detail}}
	return sp, nil
}

// Check is satisfied without contacting the host for a published release;
// Describe already verified it during planning and again before approval.
func (st *releaseStageT) Check(ctx context.Context, sc *seed.StageContext) (bool, error) {
	if s, errs := parseSettings(sc.Plan.Inputs); len(errs) == 0 && s.source != ReleaseSourceLocal {
		return true, nil
	}
	return st.stage.Check(ctx, sc)
}

// unavailableError describes a missing or unreachable release asset.
func unavailableError(s settings, what, url, problem string) error {
	return fmt.Errorf("MuniBot release %s: %s at %s %s. Publish release %s with deploy/install.sh, checksums.txt, and the linux archives, pin a published release, or validate a local build with release.local_archive and release.local_installer (see docs/operations.md, \"Seed release artifacts\")",
		s.release, what, url, problem, s.release)
}

func fetchAsset(ctx context.Context, c *http.Client, s settings, what, url string, ranged bool) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	if ranged {
		req.Header.Set("Range", "bytes=0-0")
	}
	resp, err := c.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, unavailableError(s, what, url, "is unreachable ("+requestFailure(err)+")")
	}
	defer resp.Body.Close()
	okStatus := resp.StatusCode == http.StatusOK || ranged && resp.StatusCode == http.StatusPartialContent
	if !okStatus {
		return nil, unavailableError(s, what, url, fmt.Sprintf("returned HTTP %d", resp.StatusCode))
	}
	if ranged {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<10))
		return nil, nil
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxSmallAsset+1))
	if err != nil {
		return nil, unavailableError(s, what, url, "could not be read ("+requestFailure(err)+")")
	}
	if len(b) > maxSmallAsset {
		return nil, fmt.Errorf("MuniBot release %s: %s at %s is larger than %d bytes", s.release, what, url, maxSmallAsset)
	}
	return b, nil
}

// requestFailure classifies a failed request without its message, which can
// name a redirect target such as a signed CDN URL that must not reach the
// plan or journal.
func requestFailure(err error) string {
	var (
		dnsErr  *net.DNSError
		opErr   *net.OpError
		certErr *tls.CertificateVerificationError
		netErr  net.Error
	)
	switch {
	case errors.As(err, &netErr) && netErr.Timeout():
		return "timed out"
	case errors.As(err, &dnsErr):
		return "DNS lookup failed"
	case errors.As(err, &certErr):
		return "TLS certificate verification failed"
	case errors.As(err, &opErr):
		return "connection failed"
	case errors.Is(err, io.ErrUnexpectedEOF):
		return "connection closed early"
	}
	return "request failed"
}

// checksumEntryAWK selects the checksums.txt entry for the archive named by
// the awk variable name, and fails unless there is exactly one. An entry is
// exactly two fields, the digest and the bare name; binary-mode "*name"
// entries are not accepted. checksumEntries applies the same rule in Go.
const checksumEntryAWK = `NF == 2 && $2 == name { line = $0; n++ } END { if (n != 1) exit 1; print line }`

// checksumEntries counts the checksums.txt entries for name under the rule
// of checksumEntryAWK, which the host verifier uses.
func checksumEntries(sums []byte, name string) int {
	n := 0
	for line := range strings.Lines(string(sums)) {
		if f := strings.Fields(line); len(f) == 2 && f[1] == name {
			n++
		}
	}
	return n
}

// verifyPublished checks a published release over HTTPS. It sends no
// credentials.
func verifyPublished(ctx context.Context, c *http.Client, s settings) (string, error) {
	installerURL := fmt.Sprintf(installScriptURL, s.release)
	base := fmt.Sprintf(releaseDownloadURL, s.release)
	installer, err := fetchAsset(ctx, c, s, "installer deploy/install.sh", installerURL, false)
	if err != nil {
		return "", err
	}
	if got := sha256Hex(installer); got != s.installerSHA {
		return "", fmt.Errorf("MuniBot release %s: installer at %s has SHA-256 %s, but the plan pins %s; check settings.%s", s.release, installerURL, got, s.installerSHA, SettingInstallerSHA256)
	}
	if !bytes.Contains(installer, []byte(offlineInstallMarker)) {
		return "", fmt.Errorf("MuniBot release %s: installer at %s cannot install from verified files (%s), which seed requires; pin a newer release or validate a local build with release.local_archive and release.local_installer", s.release, installerURL, offlineInstallMarker)
	}
	sums, err := fetchAsset(ctx, c, s, "asset checksums.txt", base+"/checksums.txt", false)
	if err != nil {
		return "", err
	}
	if got := sha256Hex(sums); got != s.checksumsSHA {
		return "", fmt.Errorf("MuniBot release %s: checksums.txt at %s has SHA-256 %s, but the plan pins %s; check settings.%s", s.release, base+"/checksums.txt", got, s.checksumsSHA, SettingChecksumsSHA256)
	}
	name := archiveName(s.release, s.serverArch)
	switch checksumEntries(sums, name) {
	case 0:
		return "", fmt.Errorf("MuniBot release %s: checksums.txt lists no %s, the archive for the selected linux/%s server type; pick a server type for an architecture the release includes, or pin a release that includes linux/%s", s.release, name, s.serverArch, s.serverArch)
	case 1:
	default:
		return "", fmt.Errorf("MuniBot release %s: checksums.txt lists %s more than once", s.release, name)
	}
	if _, err := fetchAsset(ctx, c, s, "asset "+name, base+"/"+name, true); err != nil {
		return "", err
	}
	return fmt.Sprintf("verified: MuniBot %s is published; install.sh and checksums.txt match the approved digests and %s for the linux/%s server is reachable.", s.release, name, s.serverArch), nil
}

// verifyLocal checks the local artifacts against the plan digests.
func verifyLocal(s settings) error {
	installer, err := readLimited(s.localInstaller, maxLocalInstaller)
	if err != nil {
		return fmt.Errorf("read local installer: %w", err)
	}
	if !bytes.Contains(installer, []byte(offlineInstallMarker)) {
		return fmt.Errorf("local installer %s cannot install from verified files (%s); use deploy/install.sh from this checkout", s.localInstaller, offlineInstallMarker)
	}
	if got := sha256Hex(installer); got != s.installerSHA {
		return fmt.Errorf("local installer %s has SHA-256 %s, but the plan pins %s; it changed since planning, so create a new plan", s.localInstaller, got, s.installerSHA)
	}
	got, err := hashFile(s.localArchive)
	if err != nil {
		return fmt.Errorf("read local release archive: %w", err)
	}
	if got != s.archiveSHA {
		return fmt.Errorf("local release archive %s has SHA-256 %s, but the plan pins %s; it changed since planning, so create a new plan", s.localArchive, got, s.archiveSHA)
	}
	return nil
}

func readLimited(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("%s is larger than %d bytes", path, limit)
	}
	return b, nil
}

// localArtifact is one file staged on the host.
type localArtifact struct {
	name string
	sha  string
	data func() ([]byte, error)
}

func localArtifacts(s settings) []localArtifact {
	return []localArtifact{
		{"install.sh", s.installerSHA, func() ([]byte, error) { return readLimited(s.localInstaller, maxLocalInstaller) }},
		{"checksums.txt", s.checksumsSHA, func() ([]byte, error) { return localChecksums(s.archiveSHA, s.archiveName), nil }},
		{s.archiveName, s.archiveSHA, func() ([]byte, error) { return os.ReadFile(s.localArchive) }},
	}
}

// stagedSums is sha256sum --check input for every staged artifact.
func stagedSums(s settings) string {
	var b strings.Builder
	for _, a := range localArtifacts(s) {
		fmt.Fprintf(&b, "%s  %s\n", a.sha, a.name)
	}
	return b.String()
}

func archShell(s settings) string {
	return `case "$(uname -m)" in x86_64|amd64) arch=amd64 ;; aarch64|arm64) arch=arm64 ;; *) arch="$(uname -m)" ;; esac
if [ "$arch" != ` + shellQuote(s.localArch) + ` ]; then echo "host architecture $arch does not match the local release archive ` + s.archiveName + `; build the linux/$arch archive and create a new plan" >&2; exit 4; fi`
}

func (st *releaseStageT) checkHost(ctx context.Context, h *host) (bool, error) {
	ok, _, err := h.probe(ctx, Command{Name: "release.check", Script: script(
		archShell(h.s),
		`staged=`+shellQuote(stagingDir(h.s)),
		`test -d "$staged" || exit 3`,
		`printf '%s' `+shellQuote(stagedSums(h.s))+` | (cd "$staged" && sha256sum --check --status -) || exit 3`,
	)})
	return ok, err
}

func (st *releaseStageT) upload(ctx context.Context, h *host) error {
	if err := verifyLocal(h.s); err != nil {
		return seed.NeedsOperator(err)
	}
	for _, a := range localArtifacts(h.s) {
		data, err := a.data()
		if err != nil {
			return seed.NeedsOperator(fmt.Errorf("read local artifact %s: %w", a.name, err))
		}
		if sha256Hex(data) != a.sha {
			return seed.NeedsOperator(fmt.Errorf("local artifact %s changed since planning; create a new plan", a.name))
		}
		if _, err := h.exec(ctx, Command{
			Name: "release.upload",
			Script: script(
				archShell(h.s),
				`umask 077`,
				seedLockShell,
				`staged=`+shellQuote(stagingDir(h.s)),
				`install -d -m 0700 `+shellQuote(stagingRoot)+` "$staged"`,
				`part="$staged/.`+a.name+`.part"`,
				`cat > "$part"`,
				`echo `+shellQuote(a.sha+"  ."+a.name+".part")+` | (cd "$staged" && sha256sum --check --status -) || { rm -f "$part"; echo "uploaded `+a.name+` does not match SHA-256 `+a.sha+`" >&2; exit 1; }`,
				`mv -f "$part" "$staged/`+a.name+`"`,
			),
			Stdin: data,
		}); err != nil {
			return err
		}
	}
	return nil
}
