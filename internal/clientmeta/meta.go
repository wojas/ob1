package clientmeta

import (
	"fmt"
	"runtime/debug"
	"strings"
	"sync"
)

const RepositoryURL = "https://github.com/wojas/ob1"

var (
	userAgentOnce sync.Once
	userAgent     string

	versionOnce sync.Once
	version     string
)

// Version returns the version of the program, with the commit if it is known.
func Version() string {
	versionOnce.Do(func() {
		var revision string
		version, revision = buildVersion()
		if revision != "" {
			version += " (commit " + revision + ")"
		}
	})
	return version
}

func UserAgent() string {
	userAgentOnce.Do(func() {
		userAgent = buildUserAgent()
	})

	return userAgent
}

func buildUserAgent() string {
	version, revision := buildVersion()
	if revision == "" {
		return fmt.Sprintf("ob1/%s (%s)", version, RepositoryURL)
	}
	return fmt.Sprintf("ob1/%s (%s; commit %s)", version, RepositoryURL, revision)
}

func buildVersion() (version string, revision string) {
	version = "dev"
	modified := false

	if info, ok := debug.ReadBuildInfo(); ok {
		if strings.TrimSpace(info.Main.Version) != "" && info.Main.Version != "(devel)" {
			version = info.Main.Version
		}

		for _, setting := range info.Settings {
			switch setting.Key {
			case "vcs.revision":
				revision = shortRevision(setting.Value)
			case "vcs.modified":
				modified = setting.Value == "true"
			}
		}
	}

	if modified && revision != "" {
		revision += "-dirty"
	}

	return version, revision
}

func shortRevision(value string) string {
	trimmed := strings.TrimSpace(value)
	if len(trimmed) > 12 {
		return trimmed[:12]
	}

	return trimmed
}
