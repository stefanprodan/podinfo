// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package limits

import (
	"math"
	"time"
)

const (
	// MaxBodySize is the largest request body, cache value and store file.
	MaxBodySize = 10 << 20 // 10 MiB

	// MaxCacheKeySize is the longest cache key.
	MaxCacheKeySize = 1 << 10 // 1 KiB

	// MaxBackendResponseSize is the largest echo response read from a backend.
	MaxBackendResponseSize = 64 << 20 // 64 MiB

	// MaxLoggedPayloadSize is the largest payload logged at debug level;
	// larger ones are logged with their size only.
	MaxLoggedPayloadSize = 64 << 10 // 64 KiB

	// MaxEchoDepth is the depth from the first echo service at which a
	// service stops calling its backends and reports them as failed.
	MaxEchoDepth = 10

	// MaxDelaySeconds is the longest delay in seconds that fits a time.Duration
	// without overflow.
	MaxDelaySeconds = math.MaxInt64 / int64(time.Second)
)
