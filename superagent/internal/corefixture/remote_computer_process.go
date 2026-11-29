package corefixture

import (
	"crypto/x509"
	"encoding/pem"
	"path/filepath"
	"testing"
)

const (
	RemoteComputerFixture = `remoteComputer:
  cua:
    relayURL: %s/proxy/cua/
    auth:
      mode: static
      adminTokenFile: ./relay-admin.token
      accessTokenFile: ./relay-access.token
`
	RelayAdminFixture  = "fixture-relay-administrator"
	RelayAccessFixture = "fixture-relay-machine-access"
	LegacyRoleMCPPath  = "/apis/core/v1/mcp"
)

func RemoteComputerFixtureFiles(t *testing.T, f *Fixture) {
	t.Helper()
	WriteFile(t, filepath.Join(f.Dir, "relay-admin.token"), RelayAdminFixture+"\n")
	WriteFile(t, filepath.Join(f.Dir, "relay-access.token"), RelayAccessFixture+"\n")
}

func WriteTestCA(t *testing.T, f *Fixture, certificate *x509.Certificate) {
	t.Helper()
	WriteFile(t, filepath.Join(f.Dir, "relay-ca.pem"),
		string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate.Raw})))
}
