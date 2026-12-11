//go:build !linux

package harden

func noDump() error { return nil }
