package bootstrap

import (
	"context"
	"fmt"
	"strings"

	"github.com/muniperez/munibot/internal/seed"
)

// EgressProxyImage is the tag `munibot serve` expects for the sandbox egress
// proxy unless sandbox.egress.proxy_image overrides it; a custom image is
// operator-managed and never provisioned by seed. It matches
// internal/sandbox/docker.DefaultProxyImage.
const EgressProxyImage = "munibot-egress-proxy:local"

// egressProxyLabel records the release archive digest an image was built from.
const egressProxyLabel = "io.munibot.release-archive-sha256"

// egressProxyStage imports the static egress-proxy binary shipped in the
// verified release archive as EgressProxyImage. It needs no registry.
func egressProxyStage(cfg *Config) *stage {
	// releaseDigest sets $want to the archive digest from the verified
	// checksums.txt in the cache. Only apply uses the archive itself, from a
	// private verified copy.
	releaseDigest := func(s settings) []string {
		return []string{
			releaseShell(s),
			`verify_release "$cache" || exit 3`,
			`want=${line%% *}`,
		}
	}
	return &stage{
		cfg: cfg, name: StageEgressProxy, phase: seed.StateConfiguring,
		plan: func(_ seed.Inputs, s settings, _ []error) seed.StagePlan {
			return seed.StagePlan{
				Summary: fmt.Sprintf("Import the egress-proxy binary from the MuniBot %s release archive as the Docker image %s (no registry). The archive must match checksums.txt with SHA-256 %s; the image is labeled %s with the archive's digest, and an image carrying the expected label is left alone.", s.release, EgressProxyImage, s.checksumsSHA, egressProxyLabel),
				Outputs: []string{OutputEgressProxyImage},
				Warnings: []string{
					fmt.Sprintf("Seed provisions only the default image %s. A custom sandbox.egress.proxy_image is operator-managed: seed neither builds nor checks it, and `munibot serve` refuses to start until it is present.", EgressProxyImage),
				},
			}
		},
		check: func(ctx context.Context, h *host) (bool, error) {
			ok, out, err := h.probe(ctx, Command{Name: "egress_proxy.check", Script: script(append(releaseDigest(h.s),
				`have=$(docker image inspect --format '{{index .Config.Labels "`+egressProxyLabel+`"}}' `+EgressProxyImage+` 2>/dev/null) || exit 3`,
				`[ "$have" = "$want" ] || exit 3`,
				`echo "$want"`,
			)...)})
			if err != nil || !ok {
				return false, err
			}
			return true, h.sc.RecordOutput(ctx, OutputEgressProxyImage, strings.TrimSpace(out))
		},
		apply: func(ctx context.Context, h *host) error {
			_, err := h.exec(ctx, Command{Name: "egress_proxy.apply", Script: script(
				releaseShell(h.s),
				`umask 077`,
				`install -d -m 0700 /run/munibot-seed`,
				`dir=$(mktemp -d /run/munibot-seed/egress-proxy.XXXXXX)`,
				`trap 'rm -rf "$dir"' EXIT`,
				// Verify and extract a private copy so the archive can't change
				// between the digest check and its use.
				`cp "$cache/checksums.txt" "$cache/$archive" "$dir/" || exit 3`,
				`verify_release "$dir" || exit 4`,
				`want=${line%% *}`,
				`mkdir "$dir/out"`,
				`tar -xzf "$dir/$archive" -C "$dir/out" egress-proxy || { echo "release $tag has no egress-proxy binary" >&2; exit 4; }`,
				`chmod 0755 "$dir/out/egress-proxy"`,
				`tar -C "$dir/out" -cf - egress-proxy | docker import`+
					` --change 'USER 65534:65534' --change 'EXPOSE 3128' --change 'ENTRYPOINT ["/egress-proxy"]'`+
					` --change "LABEL `+egressProxyLabel+`=$want" --change 'LABEL org.opencontainers.image.title=munibot-egress-proxy'`+
					` - `+EgressProxyImage+` >/dev/null`,
			)})
			return err
		},
	}
}
