package model

import "time"

func NormalizeChangeTime(raw string) (string, error) {
	at, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return "", Problem("invalid_argument", "change time must be RFC 3339")
	}
	return at.UTC().Format(UTCTimestamp), nil
}
