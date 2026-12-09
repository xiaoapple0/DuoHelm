package secrets

// macOS：经 /usr/bin/security -i 访问钥匙串，见 keyring_security.go。
func newPlatformKeyring() (keyringBackend, error) {
	return &securityKeyring{bin: securityBin}, nil
}
