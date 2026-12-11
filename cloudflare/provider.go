package cloudflare

import "errors"

// New validates the config locally and makes no API call.
func New(cfg Config) (Provider, error) {
	return nil, errors.New("not implemented")
}

// HostKey derives the host key.
func HostKey(engineID, instance string) (string, error) {
	return "", errors.New("not implemented")
}
