package componentintegration_test

import (
	"time"

	"github.com/zoumo/mass/massd/pkg/transport"
)

func withTestWriteTimeout(opts transport.Options) transport.Options {
	if opts.WriteTimeout <= 0 {
		opts.WriteTimeout = time.Second
	}
	return opts
}
