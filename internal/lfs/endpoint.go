package lfs

import (
	"bytes"
	"fmt"
	"strings"

	"github.com/go-git/go-git/v5/plumbing/format/config"

	"github.com/ziad-hsn/gitlfs-csi/internal/transport"
)

// ConfigFile is the file in a repository's root that git-lfs reads settings from. It has the
// format of a Git config file.
const ConfigFile = ".lfsconfig"

// MaxConfigFileSize is the largest ConfigFile a caller should read from a repository.
const MaxConfigFileSize = 64 << 10

// ResolveEndpoint returns the URL of the LFS API for a repository. The first of these that is set
// wins:
//
//  1. configured, the URL an administrator set for the repository;
//  2. lfs.url in the repository's ConfigFile, whose contents are configFile (nil when the
//     repository has none);
//  3. the Git URL followed by "/info/lfs", with ".git" added first when the Git URL lacks it.
//
// Each candidate must satisfy transport.BaseURL. A ConfigFile that sets remote.<name>.lfsurl but
// not lfs.url is an error: there are no remote names here, and ignoring the setting would send
// requests to a server the repository does not use.
func ResolveEndpoint(configured string, configFile []byte, gitURL string) (string, error) {
	if configured != "" {
		u, err := transport.BaseURL(configured)
		if err != nil {
			return "", fmt.Errorf("configured LFS URL: %w", err)
		}
		return u, nil
	}
	if configFile != nil {
		raw, err := configFileURL(configFile)
		if err != nil {
			return "", err
		}
		if raw != "" {
			u, err := transport.BaseURL(raw)
			if err != nil {
				return "", fmt.Errorf("%s: lfs.url: %w", ConfigFile, err)
			}
			return u, nil
		}
	}
	base, err := transport.BaseURL(gitURL)
	if err != nil {
		return "", fmt.Errorf("git URL: %w", err)
	}
	if !strings.HasSuffix(base, ".git") {
		base += ".git"
	}
	return base + "/info/lfs", nil
}

// configFileURL returns lfs.url from the contents of a ConfigFile, or "" when it is not set.
func configFileURL(configFile []byte) (string, error) {
	cfg := config.New()
	if err := config.NewDecoder(bytes.NewReader(configFile)).Decode(cfg); err != nil {
		return "", fmt.Errorf("%s: %w", ConfigFile, err)
	}
	if cfg.HasSection("lfs") {
		if u := cfg.Section("lfs").Option("url"); u != "" {
			return u, nil
		}
	}
	if cfg.HasSection("remote") {
		for _, remote := range cfg.Section("remote").Subsections {
			if remote.HasOption("lfsurl") {
				return "", fmt.Errorf("%s: remote.%s.lfsurl is set but lfs.url is not; set lfs.url", ConfigFile, remote.Name)
			}
		}
	}
	return "", nil
}
