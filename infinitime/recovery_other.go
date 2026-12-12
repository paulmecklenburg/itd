//go:build !linux

package infinitime

import (
	"context"
	"errors"
)

// RecoverFirmware is only supported on Linux with BlueZ.
func RecoverFirmware(ctx context.Context, opts RecoveryDFUOptions) (RecoveryResult, error) {
	return RecoveryResult{}, errors.New("recovery DFU is only supported on Linux with BlueZ")
}
