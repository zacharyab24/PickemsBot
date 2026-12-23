/* release.go
 * Reads the current release from the changelog and tracks which servers still
 * have to be told about it.
 */

package app

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"pickems-bot/store"
)

// Release is one version's changelog entry.
type Release struct {
	Version string // e.g. "4.1"; empty when the changelog has no release
	Notes   string
}

var releaseHeading = regexp.MustCompile(`^## v?(\d+(?:\.\d+)*)\s*$`)

// LatestRelease returns the first "## <version>" entry of a changelog, which
// lists the newest release first. Other "## " headings, such as "Unreleased",
// are skipped.
func LatestRelease(changelog string) Release {
	var (
		version string
		notes   []string
	)
	for _, line := range strings.Split(strings.ReplaceAll(changelog, "\r\n", "\n"), "\n") {
		if strings.HasPrefix(line, "## ") {
			if version != "" {
				break
			}
			if m := releaseHeading.FindStringSubmatch(line); m != nil {
				version = m[1]
			}
			continue
		}
		if version != "" {
			notes = append(notes, line)
		}
	}
	return Release{Version: version, Notes: strings.TrimSpace(strings.Join(notes, "\n"))}
}

// newerVersion reports whether dotted version a is newer than b. Missing parts
// count as zero, and an empty b is older than everything.
func newerVersion(a, b string) bool {
	if b == "" {
		return a != ""
	}
	as, bs := strings.Split(a, "."), strings.Split(b, ".")
	part := func(parts []string, i int) int {
		if i >= len(parts) {
			return 0
		}
		n, _ := strconv.Atoi(parts[i])
		return n
	}
	for i := 0; i < max(len(as), len(bs)); i++ {
		if x, y := part(as, i), part(bs, i); x != y {
			return x > y
		}
	}
	return false
}

// PendingReleaseSubscriptions returns the guilds with release notes turned on
// that have not been told about the current release.
func (a *App) PendingReleaseSubscriptions(ctx context.Context) ([]store.ReleaseSubscription, error) {
	if a.Release.Version == "" {
		return nil, nil
	}
	subs, err := a.Store.ListReleaseSubscriptions(ctx)
	if err != nil {
		return nil, fmt.Errorf("PendingReleaseSubscriptions: %w", err)
	}
	var pending []store.ReleaseSubscription
	for _, sub := range subs {
		if newerVersion(a.Release.Version, sub.LastAnnouncedVersion) {
			pending = append(pending, sub)
		}
	}
	return pending, nil
}

// MarkReleaseAnnounced records that a guild was told about the current release.
func (a *App) MarkReleaseAnnounced(ctx context.Context, guildID string) error {
	return a.Store.MarkReleaseAnnounced(ctx, guildID, a.Release.Version)
}

// ReleaseChannel returns the guild's release notes channel, or "" if they are off.
func (a *App) ReleaseChannel(ctx context.Context, guildID string) (string, error) {
	return a.Store.GetReleaseChannel(ctx, guildID)
}

// SetReleaseChannel turns release notes on in channelID, or off when it is "".
// The first post is for the release after the current one.
func (a *App) SetReleaseChannel(ctx context.Context, guildID, channelID string) error {
	return a.Store.SetReleaseChannel(ctx, guildID, channelID, a.Release.Version)
}
