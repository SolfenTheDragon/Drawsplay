//go:build !linux

package main

func platformDependencyWarnings() map[string]string { return nil }

func x11SessionActive() bool { return false }

func waylandSessionActive() bool { return false }

func waylandVirtualDisplayName() string { return "" }

func x11VirtualDisplayReady() bool { return false }

func refreshX11VkmsWarning() {}

func x11DisplayFix() (fix, label, action string) { return "", "", "" }

func ensureX11VirtualDisplayAsync(reason string, mayPrompt bool) {}

func touchSetupItem(cfg settings) (setupCheckItem, bool) { return setupCheckItem{}, false }
