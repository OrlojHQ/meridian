package capsuleproto

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

var errSetupDependencies = errors.New("harness_dependency_install_failed")

const setupDependencyConcurrency = 4

func installSetupDependencies(ctx context.Context, home string, packages []string) error {
	if len(packages) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	env := setupEnvironment(childEnvironment(nil), map[string]string{
		"HOME": home,
		"PATH": "/opt/meridian-node/bin:" + os.Getenv("PATH"),
	})
	seen := make(map[string]struct{}, len(packages))
	unique := make([]string, 0, len(packages))
	for _, pkg := range packages {
		if _, dup := seen[pkg]; dup {
			continue
		}
		seen[pkg] = struct{}{}
		unique = append(unique, pkg)
	}
	sem := make(chan struct{}, setupDependencyConcurrency)
	var (
		wg       sync.WaitGroup
		errOnce  sync.Once
		firstErr error
	)
loop:
	for _, pkg := range unique {
		pkg := pkg
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			errOnce.Do(func() { firstErr = errSetupDependencies })
			break loop
		}
		if ctx.Err() != nil {
			<-sem
			errOnce.Do(func() { firstErr = errSetupDependencies })
			break loop
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			// Populate npm's execution cache without running package code. The only
			// command executed after installation is the image's fixed /bin/true.
			args := []string{"exec", "--cache", filepath.Join(home, ".npm"), "--userconfig=/dev/null", "--globalconfig=" + filepath.Join(home, ".meridian-npm-globalrc"), "--registry=https://registry.npmjs.org", "--ignore-scripts", "--no-audit", "--no-fund", "--loglevel=error", "--yes", "--package=" + pkg, "--", "/bin/true"}
			command := exec.CommandContext(ctx, "/opt/meridian-node/bin/npm", args...)
			command.Dir = home
			command.Env = env
			command.Stdout = io.Discard
			command.Stderr = io.Discard
			command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			command.Cancel = func() error {
				if command.Process == nil {
					return nil
				}
				err := syscall.Kill(-command.Process.Pid, syscall.SIGKILL)
				if errors.Is(err, syscall.ESRCH) {
					return os.ErrProcessDone
				}
				return err
			}
			command.WaitDelay = 2 * time.Second
			if err := command.Run(); err != nil {
				errOnce.Do(func() {
					firstErr = errSetupDependencies
					cancel()
				})
			}
		}()
	}
	wg.Wait()
	return firstErr
}
