//go:build !linux

package sdk

func disableDumping() error { return nil }
