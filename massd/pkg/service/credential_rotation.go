package service

import (
	"os"
	"path/filepath"

	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

// Only explicit HTTP Authorization references in the original credential
// group participate. Runtime defaults and all other headers remain independent.
func rotatedCredentialServers(session resource.Session, rotation resource.CredentialRotation) (*[]runtime.MCPServer, error) {
	meta := session.Metadata
	previous, next := rotation.Previous, rotation.Next
	if session.Status.State != "offline" || meta.UID == "" || meta.UID != rotation.SessionUID ||
		meta.ResourceVersion == "" || meta.ResourceVersion != rotation.ResourceVersion || session.Spec.MCPServers == nil {
		return nil, resumeOwnerConflict()
	}
	path := rotation.PreviousPath
	dir := filepath.Dir(path)
	if previous.ID == "" || next.ID == "" || previous.ID == next.ID || previous.Generation < 1 ||
		next.Generation <= previous.Generation || !filepath.IsAbs(path) ||
		path != filepath.Join(dir, previous.FileName(meta.Namespace, meta.Name)) {
		return nil, resumeOwnerConflict()
	}
	target := filepath.Join(dir, next.FileName(meta.Namespace, meta.Name))
	servers := runtime.CloneMCPServers(*session.Spec.MCPServers)
	matched := false
	for _, server := range servers {
		if server.Type != runtime.MCPTransportHTTP {
			continue
		}
		for _, header := range server.Headers {
			if header.Name != "Authorization" || header.ValueFrom == nil {
				continue
			}
			ref := header.ValueFrom.FileKeyRef
			if ref != nil && ref.Path == path && ref.Key == "AUTHORIZATION" {
				ref.Path = target
				matched = true
			}
		}
	}
	if !matched {
		return nil, resumeOwnerConflict()
	}
	parent, err := os.Lstat(dir)
	if err != nil || !parent.IsDir() || parent.Mode().Perm()&0o077 != 0 {
		return nil, runtime.FailedPrecondition("credential directory must be private")
	}
	file, err := os.Lstat(target)
	if err != nil || !file.Mode().IsRegular() || file.Mode().Perm()&0o077 != 0 {
		return nil, runtime.FailedPrecondition("private credential file unavailable")
	}
	return &servers, nil
}
