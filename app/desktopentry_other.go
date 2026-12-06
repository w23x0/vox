//go:build !linux

package main

func ensureDesktopEntry(string) (bool, error) { return false, nil }
