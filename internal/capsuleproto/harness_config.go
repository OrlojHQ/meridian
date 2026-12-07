package capsuleproto

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"

	"github.com/OrlojHQ/meridian/internal/harness"
)

const defaultTrustedHarnessDirectory = "/etc/meridian/harnesses.d"

var errHarnessConfigurationUnavailable = errors.New("harness configuration unavailable")

func (s *Server) loadTrustedHarnesses() ([]harness.Profile, error) {
	if s.config.TrustedHarnessDirectory != defaultTrustedHarnessDirectory {
		return readTrustedHarnesses(s.config.TrustedHarnessDirectory)
	}
	s.trustedHarnessesMu.Lock()
	defer s.trustedHarnessesMu.Unlock()
	if s.trustedHarnessesLoaded {
		return s.trustedHarnesses, nil
	}
	profiles, err := readTrustedHarnesses(s.config.TrustedHarnessDirectory)
	if err != nil {
		return nil, err
	}
	s.trustedHarnesses = profiles
	s.trustedHarnessesLoaded = true
	return s.trustedHarnesses, nil
}

func readTrustedHarnesses(directory string) ([]harness.Profile, error) {
	entries, err := os.ReadDir(directory)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read trusted harness directory: %w", err)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	var profiles []harness.Profile
	for _, entry := range entries {
		if filepath.Ext(entry.Name()) != ".yaml" {
			continue
		}
		if !entry.Type().IsRegular() {
			return nil, fmt.Errorf("trusted harness manifest %q is not a regular file", entry.Name())
		}
		path := filepath.Join(directory, entry.Name())
		file, openErr := os.Open(path)
		if openErr != nil {
			return nil, fmt.Errorf("open trusted harness manifest %q: %w", entry.Name(), openErr)
		}
		parsed, parseErr := harness.Parse(file)
		closeErr := file.Close()
		if parseErr != nil {
			return nil, fmt.Errorf("parse trusted harness manifest %q: %w", entry.Name(), parseErr)
		}
		if closeErr != nil {
			return nil, fmt.Errorf("close trusted harness manifest %q: %w", entry.Name(), closeErr)
		}
		profiles = append(profiles, parsed.Harnesses...)
	}
	return profiles, nil
}

func (s *Server) loadHarnessConfig() (harness.Config, error) {
	config := harness.Config{Version: harness.CurrentVersion}
	found := false

	trusted, err := s.loadTrustedHarnesses()
	if err != nil {
		return harness.Config{}, err
	}
	if len(trusted) > 0 {
		config.Harnesses = append(config.Harnesses, trusted...)
		found = true
	}

	projectPath := filepath.Join(s.config.Workspace, ".meridian", "project.yaml")
	project, err := os.Open(projectPath)
	if err == nil {
		parsed, parseErr := harness.Parse(project)
		closeErr := project.Close()
		if parseErr != nil {
			return harness.Config{}, fmt.Errorf("parse repository harness configuration: %w", parseErr)
		}
		if closeErr != nil {
			return harness.Config{}, fmt.Errorf("close repository harness configuration: %w", closeErr)
		}
		// An image owns every interaction mode of the names it defines, so a
		// repository cannot add a structured adapter under a trusted name.
		for _, profile := range parsed.Harnesses {
			if config.Has(profile.Name) {
				return harness.Config{}, fmt.Errorf("duplicate harness profile name %q", profile.Name)
			}
		}
		config.Harnesses = append(config.Harnesses, parsed.Harnesses...)
		found = true
	} else if !errors.Is(err, fs.ErrNotExist) {
		return harness.Config{}, fmt.Errorf("open repository harness configuration: %w", err)
	}

	if !found {
		return harness.Config{}, errHarnessConfigurationUnavailable
	}
	if err := config.Validate(); err != nil {
		return harness.Config{}, err
	}
	return config, nil
}
