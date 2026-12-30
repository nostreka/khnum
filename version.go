package main

import (
	"fmt"
	"runtime/debug"
	"strings"
)

var (
	buildVersion = "dev"
	buildCommit  = ""
	buildDate    = ""
)

func versionString() string {
	return formatVersion(buildVersion, buildCommit, buildDate, debug.ReadBuildInfo)
}

func formatVersion(version, commit, date string, readBuildInfo func() (*debug.BuildInfo, bool)) string {
	v := strings.TrimSpace(version)
	c := strings.TrimSpace(commit)
	d := strings.TrimSpace(date)
	modified := false

	if readBuildInfo != nil {
		if info, ok := readBuildInfo(); ok && info != nil {
			if (v == "" || v == "dev") && info.Main.Version != "" && info.Main.Version != "(devel)" {
				v = info.Main.Version
			}
			for _, s := range info.Settings {
				switch s.Key {
				case "vcs.revision":
					if c == "" {
						c = s.Value
					}
				case "vcs.time":
					if d == "" {
						d = s.Value
					}
				case "vcs.modified":
					if s.Value == "true" {
						modified = true
					}
				}
			}
		}
	}

	if v == "" {
		v = "dev"
	}

	var details []string
	if c != "" {
		if len(c) > 12 {
			c = c[:12]
		}
		if modified {
			c += "-dirty"
		}
		details = append(details, "commit "+c)
	}
	if d != "" {
		details = append(details, "built "+d)
	}
	if len(details) == 0 {
		return fmt.Sprintf("khnum %s", v)
	}
	return fmt.Sprintf("khnum %s (%s)", v, strings.Join(details, ", "))
}
