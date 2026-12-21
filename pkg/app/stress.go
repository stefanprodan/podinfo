// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"os"
	"runtime"

	"go.uber.org/zap"
)

var stressMemoryPayload []byte

func beginStressTest(cpus int, mem int, logger *zap.Logger) {
	if cpus > 0 {
		logger.Info("starting CPU stress", zap.Int("cores", cpus))
		for range cpus {
			go func() {
				for {
					runtime.Gosched()
				}
			}()
		}
	}

	if mem > 0 {
		name := "/tmp/podinfo.data"
		f, err := os.Create(name)

		if err != nil {
			logger.Error("memory stress failed", zap.Error(err))
		}

		if err := f.Truncate(1000000 * int64(mem)); err != nil {
			logger.Error("memory stress failed", zap.Error(err))
		}

		stressMemoryPayload, err = os.ReadFile(name)
		_ = f.Close()
		_ = os.Remove(name)
		if err != nil {
			logger.Error("memory stress failed", zap.Error(err))
		}
		logger.Info("starting MEMORY stress", zap.Int("memory", len(stressMemoryPayload)))
	}
}
