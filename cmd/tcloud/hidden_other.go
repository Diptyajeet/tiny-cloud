//go:build !linux

package main

func hiddenCommand(string, []string) (int, bool) { return 0, false }
