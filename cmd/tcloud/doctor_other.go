//go:build !linux

package main

func systemChecks(func(name string, ok bool, detail, fix string)) {}
