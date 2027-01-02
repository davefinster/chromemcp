package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chromedp/cdproto/target"
)

func TestProfileExtensions(t *testing.T) {
	dir := t.TempDir()
	if profileHasExtensions(dir) {
		t.Error("an empty profile has no extensions")
	}
	// Chrome's own directories under Extensions are not extensions.
	os.MkdirAll(filepath.Join(dir, "Default", "Extensions", "Temp"), 0o700)
	if profileHasExtensions(dir) {
		t.Error("Extensions/Temp is not an extension")
	}
	if err := writeExternalExtensions(dir, []string{"1password"}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "External Extensions", knownExtensions["1password"]+".json"))
	if err != nil || !strings.Contains(string(b), `"external_update_url":"https://clients2.google.com/service/update2/crx"`) {
		t.Errorf("the external extension file: %s %v", b, err)
	}
	if !profileHasExtensions(dir) {
		t.Error("a profile that names an extension to install has one")
	}
	dir2 := t.TempDir()
	os.MkdirAll(filepath.Join(dir2, "Default", "Extensions", knownExtensions["1password"], "8.12.50_0"), 0o700)
	if !profileHasExtensions(dir2) {
		t.Error("a profile with an installed extension has one")
	}
	// The owner's identities are used from "Profile 1" (Chrome itself is
	// signed in), with an empty "Default" beside it. On 2026-12-18 a
	// session from one, 1Password installed, was started as if it had no
	// extension, so with the switch that stops Chrome updating it.
	dir3 := t.TempDir()
	os.MkdirAll(filepath.Join(dir3, "Default"), 0o700)
	os.MkdirAll(filepath.Join(dir3, "Profile 1", "Extensions", "Temp"), 0o700)
	if profileHasExtensions(dir3) {
		t.Error("Profile 1/Extensions/Temp is not an extension")
	}
	os.MkdirAll(filepath.Join(dir3, "Profile 1", "Extensions", knownExtensions["1password"], "8.12.50_0"), 0o700)
	if !profileHasExtensions(dir3) {
		t.Error("an extension installed in Profile 1 is one")
	}
	if got := profileExtensions(dir3); len(got) != 1 || got[0] != "1password" {
		t.Errorf("the extensions in Profile 1: %v", got)
	}
	// Named for install is not installed.
	if got := profileExtensions(dir); len(got) != 0 {
		t.Errorf("the extensions of a profile that only names one: %v", got)
	}
	if err := writeExternalExtensions(dir, []string{"nope"}); err == nil {
		t.Error("an unknown extension: want error")
	}

	// A profile with extensions gets a Chrome that may fetch them.
	l := &chromeLaunch{Exe: "chrome", UserDataDir: dir, Headless: true, Width: 800, Height: 600}
	if !strings.Contains(strings.Join(l.flags(), " "), "--disable-background-networking") {
		t.Error("a plain launch should keep Chrome off the network in the background")
	}
	l.Extensions = true
	if strings.Contains(strings.Join(l.flags(), " "), "--disable-background-networking") {
		t.Error("a launch with extensions must let Chrome fetch them")
	}
}

func TestResolveExtensions(t *testing.T) {
	got, err := resolveExtensions([]string{" 1Password ", "1password", ""})
	if err != nil || len(got) != 1 || got[0] != "1password" {
		t.Errorf("got %v %v", got, err)
	}
	if _, err := resolveExtensions([]string{"ublock"}); err == nil || !strings.Contains(err.Error(), "1password") {
		t.Errorf("an unknown extension should name the known ones: %v", err)
	}
	if !extensionPage("chrome-extension://aeblfdkhhhdcdjpifhhbdiojplfjncoa/popup/index.html") || extensionPage("https://example.com/chrome-extension://") {
		t.Error("extensionPage")
	}
}

// A tab on an extension's own page is the person's: not handed to a tool,
// by default or by name.
func TestExtensionTabsAreNotTheSessions(t *testing.T) {
	s := &session{meta: sessionMeta{ID: "s-1"}, tabs: map[target.ID]*tab{}, aliases: map[string]target.ID{}}
	s.tabs["A"] = &tab{id: "A", seq: 1, alias: "t1"}
	s.tabs["B"] = &tab{id: "B", seq: 2, alias: "t2", extension: true}
	s.aliases["t1"], s.aliases["t2"] = "A", "B"
	s.setCurrent("A")
	if tb, err := s.resolveTab(""); err != nil || tb.id != "A" {
		t.Errorf("the current tab: %v %v", tb, err)
	}
	for _, ref := range []string{"t2", "B"} {
		if _, err := s.resolveTab(ref); err == nil || !strings.Contains(err.Error(), "extension") {
			t.Errorf("%s: want a refusal that says why, got %v", ref, err)
		}
	}
	s.setCurrent("B")
	if _, err := s.resolveTab(""); err == nil {
		t.Error("an extension's page as the current tab: want error")
	}
	if tb, err := s.anyTab(); err != nil || tb == nil {
		t.Errorf("the cookie jar is reached through any tab: %v", err)
	}
	if _, err := s.resolveTab("t9"); err == nil || !strings.Contains(err.Error(), "no tab") {
		t.Errorf("an unknown tab: %v", err)
	}
}

func TestStartExtensions(t *testing.T) {
	mgr, err := newManager(&managerConfig{SessionsDir: filepath.Join(t.TempDir(), "s"), IdentitiesDir: filepath.Join(t.TempDir(), "i"),
		Chrome: "/nonexistent", ViewportW: 900, ViewportH: 600, MaxRunning: 1})
	if err != nil {
		t.Fatal(err)
	}
	_, err = mgr.start(context.Background(), startOptions{Device: nativeDevice, Extensions: []string{"1password"}})
	if err == nil || !strings.Contains(err.Error(), "headful") {
		t.Errorf("a headless session here cannot have an extension installed: %v", err)
	}
	_, err = mgr.start(context.Background(), startOptions{Device: nativeDevice, Extensions: []string{"other"}})
	if err == nil || !strings.Contains(err.Error(), "1password") {
		t.Errorf("an unknown extension: %v", err)
	}
}
