package model

import (
	"crypto/rand"
	"encoding/hex"
	"time"
)

const UTCTimestamp = "2006-01-02T15:04:05.000000000Z"

func Now() string { return time.Now().UTC().Format(UTCTimestamp) }

func NewID(prefix string) string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return prefix + "_" + hex.EncodeToString(b[:])
}
