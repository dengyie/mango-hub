//go:build !linux

package netguard

import "context"

type unsupportedFirewall struct{}

func newDefaultFirewall() FirewallBackend {
	return unsupportedFirewall{}
}

func (unsupportedFirewall) Available() bool { return false }

func (unsupportedFirewall) Backend() string { return BackendNone }

func (unsupportedFirewall) ApplyQuarantine(context.Context, QuarantineSpec) error {
	return ErrUnsupportedPlatform
}

func (unsupportedFirewall) ApplyDropAll(context.Context) error {
	return ErrUnsupportedPlatform
}

func (unsupportedFirewall) Release(context.Context) error { return nil }

func (unsupportedFirewall) ReadCounters(context.Context) (uint64, uint64, error) {
	return 0, 0, nil
}

func (unsupportedFirewall) IsActive(context.Context) (bool, error) { return false, nil }
