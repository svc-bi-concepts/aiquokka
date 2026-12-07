//go:build !darwin

package claude

import "context"

func loadKeychainCredentials(context.Context, string) ([]byte, error) {
	return nil, errKeychainCredentialsNotFound
}
