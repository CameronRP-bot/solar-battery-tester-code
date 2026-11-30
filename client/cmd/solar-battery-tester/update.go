// solar-battery-tester - Tests a solar battery pack using the solar-battery-tester HAT.
// Copyright (C) 2025, The Cacophony Project
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU General Public License for more details.
//
// You should have received a copy of the GNU General Public License
// along with this program. If not, see <http://www.gnu.org/licenses/>.

package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// The tester updates itself from the GitHub releases of this repository, which
// the release workflow fills with goreleaser's .deb and checksums.
const (
	releaseRepo = "TheCacophonyProject/solar-battery-tester-code"

	updateCheckTimeout    = 15 * time.Second
	updateDownloadTimeout = 10 * time.Minute
	// The service starts as soon as the network is "online", which isn't always
	// the same as being able to reach GitHub, so the check gets a few goes.
	updateCheckAttempts  = 3
	updateCheckRetryWait = 10 * time.Second
	// A real package is a few MB; anything far bigger is not what was asked for.
	maxDownloadBytes = 100 << 20

	// dpkg runs in a unit of its own: the package's postinstall restarts this
	// service, and if dpkg were one of this service's processes that restart
	// would kill it halfway through the install.
	updateUnit = "solar-battery-tester-update"
)

// Vars rather than consts so tests can point them somewhere else.
var (
	latestReleaseURL = "https://api.github.com/repos/" + releaseRepo + "/releases/latest"
	// Downloads are kept here until they are installed. The tester owns it, so
	// it's emptied at the start of each update.
	updateDir      = "/var/lib/solar-battery-tester/update"
	installPackage = installWithSystemdRun
	// The architecture of the package to install, as goreleaser names it.
	updateArch = runtime.GOARCH
)

// release is the part of GitHub's release JSON the update needs.
type release struct {
	TagName string         `json:"tag_name"`
	Assets  []releaseAsset `json:"assets"`
}

type releaseAsset struct {
	Name string `json:"name"`
	URL  string `json:"browser_download_url"`
}

// availableUpdate is a release newer than the running version, with the package
// for this machine's architecture in it.
type availableUpdate struct {
	version      string // e.g. "0.3.0"
	debName      string
	debURL       string
	checksumsURL string
}

// semVersion is a release version, major.minor.patch.
type semVersion [3]int

var releaseVersionPattern = regexp.MustCompile(`^v?(\d+)\.(\d+)\.(\d+)$`)

// parseVersion reads a release version like "0.2.0" or "v0.2.0". Anything else --
// a snapshot build such as "0.2.1-SNAPSHOT-8a4907c", or "No version provided" from
// `go build` -- isn't one, and ok is false.
func parseVersion(s string) (v semVersion, ok bool) {
	m := releaseVersionPattern.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return v, false
	}
	for i := range v {
		n, err := strconv.Atoi(m[i+1])
		if err != nil {
			return v, false
		}
		v[i] = n
	}
	return v, true
}

func (v semVersion) less(o semVersion) bool {
	for i := range v {
		if v[i] != o[i] {
			return v[i] < o[i]
		}
	}
	return false
}

func (v semVersion) String() string {
	return fmt.Sprintf("%d.%d.%d", v[0], v[1], v[2])
}

// updateSoftware installs the latest release if it is newer than the running
// version. installed says the new package went in; when this runs as the
// service the package's postinstall restarts it, so it doesn't get to return.
//
// A build that isn't a release (a snapshot being tried out on the bench) is left
// alone unless anyVersion is set, which is the update subcommand: someone who
// asks for the latest release on a test build wants it. dryRun only reports
// what would be installed.
func updateSoftware(disp *display, anyVersion, dryRun bool) (installed bool, err error) {
	current, isRelease := parseVersion(version)
	if !isRelease {
		if !anyVersion {
			log.Infof("Running %q, which isn't a release build, so not checking for updates.", version)
			return false, nil
		}
		// Any release counts as newer than a build that isn't one.
		current = semVersion{-1, -1, -1}
	}

	log.Infof("Checking %s for a newer release than %s.", releaseRepo, version)
	disp.show("Checking update", "Version "+version)
	rel, err := fetchLatestRelease()
	if err != nil {
		return false, err
	}
	update, err := pickUpdate(current, rel, updateArch)
	if err != nil {
		return false, err
	}
	if update == nil {
		log.Infof("Already on the latest release (%s).", rel.TagName)
		return false, nil
	}
	log.Infof("Release %s is available (running %s).", update.version, version)
	if dryRun {
		return false, nil
	}

	disp.show("Installing update", "Version "+update.version, "Do not unplug")
	debPath, err := downloadUpdate(update)
	if err != nil {
		return false, err
	}
	defer os.Remove(debPath)

	log.Infof("Installing %s.", update.debName)
	if err := installPackage(debPath); err != nil {
		return false, fmt.Errorf("installing %s: %v", update.debName, err)
	}
	log.Infof("Installed %s.", update.version)
	return true, nil
}

// fetchLatestRelease asks GitHub for the repository's latest release, which
// leaves out drafts and pre-releases.
func fetchLatestRelease() (release, error) {
	var rel release
	body, err := httpGet(latestReleaseURL, updateCheckTimeout, updateCheckAttempts, 1<<20)
	if err != nil {
		return rel, fmt.Errorf("checking for an update: %v", err)
	}
	if err := json.Unmarshal(body, &rel); err != nil {
		return rel, fmt.Errorf("reading the latest release from %s: %v", latestReleaseURL, err)
	}
	return rel, nil
}

// pickUpdate returns the update in rel for arch, or nil when rel isn't newer
// than current.
func pickUpdate(current semVersion, rel release, arch string) (*availableUpdate, error) {
	latest, ok := parseVersion(rel.TagName)
	if !ok {
		return nil, fmt.Errorf("latest release %q isn't a version number", rel.TagName)
	}
	if !current.less(latest) {
		return nil, nil
	}

	// The names goreleaser gives them, from .goreleaser.yml.
	debName := fmt.Sprintf("solar-battery-tester_%s_%s.deb", latest, arch)
	checksumsName := fmt.Sprintf("solar-battery-tester_%s_checksums.txt", latest)
	update := &availableUpdate{version: latest.String(), debName: debName}
	for _, a := range rel.Assets {
		switch a.Name {
		case debName:
			update.debURL = a.URL
		case checksumsName:
			update.checksumsURL = a.URL
		}
	}
	if update.debURL == "" {
		return nil, fmt.Errorf("release %s has no %s", rel.TagName, debName)
	}
	// The checksum is what says the download is the package that was released,
	// and not a truncated or mangled one, so there's no installing without it.
	if update.checksumsURL == "" {
		return nil, fmt.Errorf("release %s has no %s", rel.TagName, checksumsName)
	}
	return update, nil
}

// downloadUpdate downloads the update's package into updateDir and checks it
// against the release's checksums, returning where it is.
func downloadUpdate(update *availableUpdate) (string, error) {
	sums, err := httpGet(update.checksumsURL, updateCheckTimeout, updateCheckAttempts, 1<<20)
	if err != nil {
		return "", fmt.Errorf("downloading the checksums: %v", err)
	}
	want, err := checksumFor(sums, update.debName)
	if err != nil {
		return "", err
	}

	if err := os.RemoveAll(updateDir); err != nil {
		return "", fmt.Errorf("clearing %s: %v", updateDir, err)
	}
	if err := os.MkdirAll(updateDir, 0o755); err != nil {
		return "", fmt.Errorf("creating %s: %v", updateDir, err)
	}

	log.Infof("Downloading %s.", update.debURL)
	deb, err := httpGet(update.debURL, updateDownloadTimeout, 1, maxDownloadBytes)
	if err != nil {
		return "", fmt.Errorf("downloading %s: %v", update.debName, err)
	}
	sum := sha256.Sum256(deb)
	if got := hex.EncodeToString(sum[:]); got != want {
		return "", fmt.Errorf("%s has checksum %s, but the release says %s", update.debName, got, want)
	}

	path := filepath.Join(updateDir, update.debName)
	if err := os.WriteFile(path, deb, 0o644); err != nil {
		return "", fmt.Errorf("saving %s: %v", update.debName, err)
	}
	return path, nil
}

// checksumFor finds name's SHA-256 in a checksums file of "<sha256>  <name>" lines.
func checksumFor(sums []byte, name string) (string, error) {
	scanner := bufio.NewScanner(bytes.NewReader(sums))
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) == 2 && fields[1] == name {
			return strings.ToLower(fields[0]), nil
		}
	}
	return "", fmt.Errorf("the release's checksums have none for %s", name)
}

// httpGet fetches url, trying up to attempts times for a network error or a
// server error, and refusing a body longer than maxBytes.
func httpGet(url string, timeout time.Duration, attempts int, maxBytes int64) ([]byte, error) {
	client := &http.Client{Timeout: timeout}
	var lastErr error
	for attempt := 1; attempt <= attempts; attempt++ {
		if attempt > 1 {
			log.Debugf("Fetching %s (attempt %d of %d): %v", url, attempt-1, attempts, lastErr)
			time.Sleep(updateCheckRetryWait)
		}
		req, err := http.NewRequest(http.MethodGet, url, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", "solar-battery-tester/"+version)
		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
		resp.Body.Close()
		if err != nil {
			lastErr = err
			continue
		}
		if resp.StatusCode >= 500 {
			lastErr = fmt.Errorf("%s answered %s", url, resp.Status)
			continue
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("%s answered %s", url, resp.Status)
		}
		if int64(len(body)) > maxBytes {
			return nil, fmt.Errorf("%s is bigger than %d bytes", url, maxBytes)
		}
		return body, nil
	}
	return nil, lastErr
}

// installWithSystemdRun installs the package with dpkg in a transient unit, so the
// postinstall restarting this service doesn't take dpkg down with it, and waits
// for it to finish.
func installWithSystemdRun(debPath string) error {
	cmd := exec.Command("systemd-run", "--unit="+updateUnit, "--wait", "--collect", "--quiet",
		"dpkg", "-i", debPath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%v: %s (see journalctl -u %s)", err, strings.TrimSpace(string(out)), updateUnit)
	}
	return nil
}
