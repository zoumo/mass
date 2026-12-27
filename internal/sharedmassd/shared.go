package sharedmassd

import "time"

const (
	ServeCommand     = "__serve-shared"
	DiscoveryTimeout = 15 * time.Second
)

type Connection struct {
	Endpoint, Socket, TokenFile, Version string
}

type Settings struct {
	Socket, DataRoot, TokenFile, Version string
}
