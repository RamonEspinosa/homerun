//go:build !linux

package system

func describeNetwork() string { return "" }

func networkDown() error { return nil }
