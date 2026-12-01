package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseVersion(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want semVersion
		ok   bool
	}{
		{"0.2.0", semVersion{0, 2, 0}, true},
		{"v1.10.3", semVersion{1, 10, 3}, true},
		{" 0.2.0\n", semVersion{0, 2, 0}, true},
		{"0.2.1-SNAPSHOT-8a4907c", semVersion{}, false},
		{"0.2.1~SNAPSHOT-8a4907c", semVersion{}, false},
		{"No version provided", semVersion{}, false},
		{"1.2", semVersion{}, false},
		{"", semVersion{}, false},
	} {
		got, ok := parseVersion(tc.in)
		if ok != tc.ok || (ok && got != tc.want) {
			t.Errorf("parseVersion(%q) = %v, %v; want %v, %v", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

func TestSemVersionLess(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"0.2.0", "0.3.0", true},
		{"0.3.0", "0.2.0", false},
		{"0.2.0", "0.2.0", false},
		{"0.9.0", "0.10.0", true}, // numeric, not string, comparison
		{"0.2.9", "1.0.0", true},
		{"1.0.0", "0.99.99", false},
	} {
		a, _ := parseVersion(tc.a)
		b, _ := parseVersion(tc.b)
		if got := a.less(b); got != tc.want {
			t.Errorf("%s < %s = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}

func testRelease(tag string) release {
	v := strings.TrimPrefix(tag, "v")
	return release{TagName: tag, Assets: []releaseAsset{
		{Name: "solar-battery-tester_" + v + "_arm64.deb", URL: "https://example.com/deb"},
		{Name: "solar-battery-tester_" + v + "_checksums.txt", URL: "https://example.com/sums"},
		{Name: "solar-battery-tester_" + v + "_linux_arm64.tar.gz", URL: "https://example.com/tgz"},
	}}
}

func TestPickUpdate(t *testing.T) {
	current := semVersion{0, 2, 0}

	t.Run("newer release", func(t *testing.T) {
		u, err := pickUpdate(current, testRelease("v0.3.0"), "arm64")
		if err != nil {
			t.Fatal(err)
		}
		if u == nil || u.version != "0.3.0" || u.debName != "solar-battery-tester_0.3.0_arm64.deb" ||
			u.debURL != "https://example.com/deb" || u.checksumsURL != "https://example.com/sums" {
			t.Errorf("got %+v", u)
		}
	})

	t.Run("same or older release", func(t *testing.T) {
		for _, tag := range []string{"v0.2.0", "v0.1.9"} {
			u, err := pickUpdate(current, testRelease(tag), "arm64")
			if err != nil || u != nil {
				t.Errorf("%s: got %+v, %v; want nothing to install", tag, u, err)
			}
		}
	})

	t.Run("no package for this arch", func(t *testing.T) {
		if _, err := pickUpdate(current, testRelease("v0.3.0"), "amd64"); err == nil {
			t.Error("want an error")
		}
	})

	t.Run("no checksums", func(t *testing.T) {
		rel := testRelease("v0.3.0")
		rel.Assets = rel.Assets[:1]
		if _, err := pickUpdate(current, rel, "arm64"); err == nil {
			t.Error("want an error")
		}
	})

	t.Run("tag isn't a version", func(t *testing.T) {
		if _, err := pickUpdate(current, testRelease("latest"), "arm64"); err == nil {
			t.Error("want an error")
		}
	})
}

func TestChecksumFor(t *testing.T) {
	sums := []byte("ABC123  solar-battery-tester_0.3.0_arm64.deb\n" +
		"def456  solar-battery-tester_0.3.0_linux_arm64.tar.gz\n")
	got, err := checksumFor(sums, "solar-battery-tester_0.3.0_arm64.deb")
	if err != nil || got != "abc123" {
		t.Errorf("got %q, %v", got, err)
	}
	if _, err := checksumFor(sums, "solar-battery-tester_0.3.0_amd64.deb"); err == nil {
		t.Error("want an error for a file that isn't listed")
	}
}

// fakeReleaseServer serves a latest release tagged tag, with deb as its arm64
// package and debSum as the checksum listed for it.
func fakeReleaseServer(t *testing.T, tag string, deb []byte, debSum string) *httptest.Server {
	t.Helper()
	v := strings.TrimPrefix(tag, "v")
	debName := "solar-battery-tester_" + v + "_arm64.deb"
	mux := http.NewServeMux()
	var srv *httptest.Server
	mux.HandleFunc("/latest", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(release{TagName: tag, Assets: []releaseAsset{
			{Name: debName, URL: srv.URL + "/deb"},
			{Name: "solar-battery-tester_" + v + "_checksums.txt", URL: srv.URL + "/sums"},
		}})
	})
	mux.HandleFunc("/deb", func(w http.ResponseWriter, r *http.Request) { w.Write(deb) })
	mux.HandleFunc("/sums", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "%s  %s\n", debSum, debName)
	})
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// withUpdateTestEnv points the updater at srv and a temporary directory, runs as
// version, and records what gets installed instead of running dpkg.
func withUpdateTestEnv(t *testing.T, srv *httptest.Server, runningVersion string) *[]string {
	t.Helper()
	oldURL, oldDir, oldInstall, oldVersion, oldArch := latestReleaseURL, updateDir, installPackage, version, updateArch
	t.Cleanup(func() {
		latestReleaseURL, updateDir, installPackage, version, updateArch = oldURL, oldDir, oldInstall, oldVersion, oldArch
	})
	updateArch = "arm64"
	latestReleaseURL = srv.URL + "/latest"
	updateDir = filepath.Join(t.TempDir(), "update")
	version = runningVersion

	var installed []string
	installPackage = func(path string) error {
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		installed = append(installed, filepath.Base(path)+":"+string(data))
		return nil
	}
	return &installed
}

func sha(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func TestUpdateSoftwareInstallsNewerRelease(t *testing.T) {
	deb := []byte("new package")
	srv := fakeReleaseServer(t, "v0.3.0", deb, sha(deb))
	installed := withUpdateTestEnv(t, srv, "0.2.0")

	ok, err := updateSoftware(nil, false, false)
	if err != nil || !ok {
		t.Fatalf("updateSoftware = %v, %v; want installed", ok, err)
	}
	want := []string{"solar-battery-tester_0.3.0_arm64.deb:new package"}
	if fmt.Sprint(*installed) != fmt.Sprint(want) {
		t.Errorf("installed %v, want %v", *installed, want)
	}
	// The download is cleaned up once it's installed.
	if entries, _ := os.ReadDir(updateDir); len(entries) != 0 {
		t.Errorf("%s still has %d files in it", updateDir, len(entries))
	}
}

func TestUpdateSoftwareUpToDate(t *testing.T) {
	deb := []byte("same package")
	srv := fakeReleaseServer(t, "v0.2.0", deb, sha(deb))
	installed := withUpdateTestEnv(t, srv, "0.2.0")

	ok, err := updateSoftware(nil, false, false)
	if err != nil || ok || len(*installed) != 0 {
		t.Errorf("updateSoftware = %v, %v, installed %v; want nothing installed", ok, err, *installed)
	}
}

func TestUpdateSoftwareRejectsBadChecksum(t *testing.T) {
	srv := fakeReleaseServer(t, "v0.3.0", []byte("mangled package"), sha([]byte("new package")))
	installed := withUpdateTestEnv(t, srv, "0.2.0")

	ok, err := updateSoftware(nil, false, false)
	if err == nil || ok || len(*installed) != 0 {
		t.Errorf("updateSoftware = %v, %v, installed %v; want a checksum error", ok, err, *installed)
	}
}

func TestUpdateSoftwareSnapshotBuild(t *testing.T) {
	deb := []byte("new package")
	srv := fakeReleaseServer(t, "v0.2.0", deb, sha(deb))

	// On boot, a build that isn't a release is left alone...
	installed := withUpdateTestEnv(t, srv, "0.2.1-SNAPSHOT-8a4907c")
	ok, err := updateSoftware(nil, false, false)
	if err != nil || ok || len(*installed) != 0 {
		t.Errorf("on boot: updateSoftware = %v, %v, installed %v; want nothing installed", ok, err, *installed)
	}

	// ...but asking for the update by hand installs the latest release over it.
	ok, err = updateSoftware(nil, true, false)
	if err != nil || !ok || len(*installed) != 1 {
		t.Errorf("by hand: updateSoftware = %v, %v, installed %v; want it installed", ok, err, *installed)
	}
}

func TestUpdateSoftwareDryRun(t *testing.T) {
	deb := []byte("new package")
	srv := fakeReleaseServer(t, "v0.3.0", deb, sha(deb))
	installed := withUpdateTestEnv(t, srv, "0.2.0")

	ok, err := updateSoftware(nil, true, true)
	if err != nil || ok || len(*installed) != 0 {
		t.Errorf("updateSoftware = %v, %v, installed %v; want nothing installed", ok, err, *installed)
	}
}

func TestUpdateSettingsEnabled(t *testing.T) {
	for _, tc := range []struct {
		toml string
		want bool
	}{
		{"", true},
		{"[update]\n", true},
		{"[update]\nenabled = true\n", true},
		{"[update]\nenabled = false\n", false},
	} {
		path := filepath.Join(t.TempDir(), "config.toml")
		if err := os.WriteFile(path, []byte(tc.toml), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := loadConfig(path)
		if err != nil {
			t.Fatalf("%q: %v", tc.toml, err)
		}
		if got := cfg.Update.enabled(); got != tc.want {
			t.Errorf("%q: enabled = %v, want %v", tc.toml, got, tc.want)
		}
	}
}
