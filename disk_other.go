//go:build !linux

package main

func seeksSlowly(string) bool { return false }
