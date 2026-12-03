package hetzner

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	"golang.org/x/crypto/ssh"

	"github.com/muniperez/munibot/internal/seed"
)

// fingerprint returns the Hetzner (MD5, colon-separated) fingerprint of an
// authorized_keys-format public key.
func fingerprint(authorizedKey string) (string, error) {
	pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(authorizedKey))
	if err != nil {
		return "", fmt.Errorf("parse ssh public key: %w", err)
	}
	return strings.TrimPrefix(ssh.FingerprintLegacyMD5(pub), "MD5:"), nil
}

// sshKeyStage registers the operator's public SSH key. It is a no-op when no
// ssh_public_key setting is given (Tailscale SSH is the default maintenance
// path).
type sshKeyStage struct{ a *adapter }

func (s *sshKeyStage) Name() string      { return StageSSHKey }
func (s *sshKeyStage) Phase() seed.State { return seed.StateProvisioning }

func (s *sshKeyStage) Describe(_ context.Context, pc seed.PlanContext) (seed.StagePlan, error) {
	sp := seed.StagePlan{Name: StageSSHKey, Phase: seed.StateProvisioning, Summary: "no SSH key requested"}
	key := pc.Inputs.Settings[SettingSSHPublicKey]
	if key == "" {
		return sp, nil
	}
	fp, err := fingerprint(key)
	if err != nil {
		return sp, nil // reported by the server stage's blocking checks
	}
	n := resolveNames(pc.Inputs)
	sp.Summary = "register the operator's public SSH key with Hetzner"
	sp.Resources = []seed.ResourcePlan{{
		Kind: "ssh_key", Name: n.sshKey, Action: seed.ActionCreate,
		Desired: map[string]string{"fingerprint": fp},
	}}
	sp.Outputs = []string{OutputSSHKeyID}
	sp.Compensation = "Retained on failure; delete the key explicitly in the Hetzner console if unwanted."
	return sp, nil
}

// find returns the key by name, else by fingerprint. A same-named key with a
// different fingerprint, or a same-named key not labeled for this instance,
// is a conflict.
func (s *sshKeyStage) find(ctx context.Context, c *hcloud.Client, sc *seed.StageContext, in seed.Inputs, n names, fp string) (*hcloud.SSHKey, error) {
	byName, _, err := c.SSHKey.GetByName(ctx, n.sshKey)
	if err != nil {
		return nil, classify("look up ssh key", err, false)
	}
	if byName != nil {
		if !isOwned(byName.Labels, in.InstanceID) {
			return nil, conflict("ssh key", n.sshKey)
		}
		if byName.Fingerprint != fp {
			return nil, seed.NeedsOperator(fmt.Errorf("hetzner ssh key %q exists with a different public key; remove it or change the key", n.sshKey))
		}
		return byName, nil
	}
	byFP, _, err := c.SSHKey.GetByFingerprint(ctx, fp)
	if err != nil {
		return nil, classify("look up ssh key by fingerprint", err, false)
	}
	return byFP, nil
}

func (s *sshKeyStage) record(ctx context.Context, sc *seed.StageContext, n names, k *hcloud.SSHKey) error {
	in := sc.Plan.Inputs
	created := isOwned(k.Labels, in.InstanceID) && createdByRun(k.Labels, sc.RunID)
	if err := sc.RecordResource(ctx, "ssh_key", n.sshKey, strconv.FormatInt(k.ID, 10), created); err != nil {
		return err
	}
	return sc.RecordOutput(ctx, OutputSSHKeyID, strconv.FormatInt(k.ID, 10))
}

func (s *sshKeyStage) Check(ctx context.Context, sc *seed.StageContext) (bool, error) {
	in := sc.Plan.Inputs
	key := in.Settings[SettingSSHPublicKey]
	if key == "" {
		return true, nil
	}
	fp, err := fingerprint(key)
	if err != nil {
		return false, seed.NeedsOperator(err)
	}
	c, err := s.a.client(ctx, sc)
	if err != nil {
		return false, err
	}
	n := resolveNames(in)
	k, err := s.find(ctx, c, sc, in, n, fp)
	if err != nil || k == nil {
		return false, err
	}
	return true, s.record(ctx, sc, n, k)
}

func (s *sshKeyStage) Apply(ctx context.Context, sc *seed.StageContext) error {
	in := sc.Plan.Inputs
	fp, err := fingerprint(in.Settings[SettingSSHPublicKey])
	if err != nil {
		return seed.NeedsOperator(err)
	}
	c, err := s.a.client(ctx, sc)
	if err != nil {
		return err
	}
	n := resolveNames(in)
	k, err := s.find(ctx, c, sc, in, n, fp)
	if err != nil {
		return err
	}
	if k == nil {
		k, _, err = c.SSHKey.Create(ctx, hcloud.SSHKeyCreateOpts{
			Name:      n.sshKey,
			PublicKey: in.Settings[SettingSSHPublicKey],
			Labels:    resourceLabels(in.InstanceID, sc.RunID),
		})
		if err != nil {
			return classify("create ssh key", err, true)
		}
		sc.Logger.Info("created hetzner ssh key", "name", n.sshKey, "id", k.ID)
	}
	return s.record(ctx, sc, n, k)
}
