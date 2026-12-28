package http

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"syscall"
	"time"
)

const (
	GitHubEgressPath         = "/internal/supervisor/core/github-egress"
	GitHubEgressStatus       = "X-Superagent-Github-Status"
	GitHubEgressPeer         = "X-Superagent-Github-Egress-Peer"
	GitHubEgressRequestBytes = 2 << 20
	GitHubEgressBodyBytes    = 1 << 20
	GitHubEgressReplyBytes   = 32 << 20
	GitHubEgressTimeout      = 4 * time.Second
)

type CredentialFileID struct {
	Device uint64
	Inode  uint64
}

func OpenedCredentialFileID(info os.FileInfo) CredentialFileID {
	stat := info.Sys().(*syscall.Stat_t)
	return credentialFileID(stat.Dev, stat.Ino)
}

func credentialFileID[Device ~int32 | ~uint32 | ~uint64](device Device, inode uint64) CredentialFileID {
	return CredentialFileID{Device: uint64(device), Inode: inode}
}

type GitHubEgressRequest struct {
	Method   string
	URI      string
	Token    string
	File     CredentialFileID
	PathHash [sha256.Size]byte
	Body     []byte
}

func DecodeGitHubEgressRequest(w http.ResponseWriter, request *http.Request) (GitHubEgressRequest, error) {
	var input GitHubEgressRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, request.Body, GitHubEgressRequestBytes))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF {
		return GitHubEgressRequest{}, errors.New("invalid GitHub egress request")
	}
	return input, nil
}

func GitHubEgressResponseHeaders() []string {
	return []string{"Link", "Retry-After", "X-Poll-Interval", "X-RateLimit-Remaining", "X-RateLimit-Reset"}
}
