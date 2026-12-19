package secrets

import "errors"

// Native vault errors are safe to return to callers. Missing entries use the
// SecretBackend Get contract (found=false); locked entries are not missing.
var (
	ErrVaultLocked      = errors.New("native vault is locked or requires interaction")
	ErrVaultNotFound    = errors.New("native vault item not found")
	ErrVaultDenied      = errors.New("native vault operation denied")
	ErrVaultUnavailable = errors.New("native vault is unavailable")
)

func isNativeVaultFailure(err error) bool {
	return errors.Is(err, ErrVaultLocked) || errors.Is(err, ErrVaultDenied) || errors.Is(err, ErrVaultUnavailable) || errors.Is(err, ErrVaultNotFound)
}
