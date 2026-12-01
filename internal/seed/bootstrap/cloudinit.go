package bootstrap

// cloudInit is the provider user-data for a new server. It holds no
// secrets, credentials, or run-specific values, because provider metadata
// services can expose user-data to processes on the host and to anyone with
// project read access. It only disables password SSH logins and installs the
// base packages the SSH stages need; everything else, including every
// credential, is applied over SSH by the bootstrap stages.
const cloudInit = `#cloud-config
ssh_pwauth: false
package_update: true
packages:
  - ca-certificates
  - curl
  - gnupg
  - jq
  - ufw
runcmd:
  - [install, -d, -m, "0755", /var/lib/munibot-seed]
  - [touch, ` + readyMarker + `]
`

// CloudInit returns the cloud-init user-data a provider stage should attach
// when it creates the server. It is constant and safe to journal or digest.
func CloudInit() string { return cloudInit }
