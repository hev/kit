//go:build linux

package sandbox

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
)

type vmRunner struct {
	scratch string
	remote  RemoteConfig
	objects RemoteStore
}

func (b *vmRunner) Init(ctx context.Context) error {
	if !filepath.IsAbs(b.scratch) || len(b.scratch) > 40 {
		return errors.New("runner: scratch must be a short absolute path")
	}
	if runtime.GOARCH != "amd64" {
		return errors.New("runner: unsupported architecture")
	}
	f, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0)
	if err != nil {
		return errors.New("runner: KVM unavailable")
	}
	defer f.Close()
	version, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), 0xae00, 0)
	if errno != 0 || version != 12 {
		return errors.New("runner: KVM unavailable")
	}
	if err = os.MkdirAll(b.scratch, 0700); err != nil {
		return errors.New("runner: storage unavailable")
	}
	probe, err := os.CreateTemp(b.scratch, ".probe-")
	if err != nil {
		return errors.New("runner: storage unavailable")
	}
	name := probe.Name()
	err = probe.Close()
	_ = os.Remove(name)
	if err != nil {
		return errors.New("runner: storage unavailable")
	}
	b.remote, err = LoadRemoteConfig()
	if err != nil || b.remote.Bucket == "" {
		return errors.New("runner: snapshot storage unconfigured")
	}
	b.objects, err = NewS3Remote(b.remote)
	return err
}
func (b *vmRunner) Run(ctx context.Context, org string, o RunnerOrder) error {
	ctx = context.WithValue(ctx, runtimeScratchKey{}, b.scratch)
	if o.Run.Timeout == 0 {
		o.Run.Timeout = 1800
	}
	// Separate local roots and remote prefixes, including base fallbacks. No org
	// can resolve another org's warmed repository or credential-free base image.
	store := Store{Dir: filepath.Join(b.scratch, "orgs", org)}
	if err := os.MkdirAll(store.Dir, 0700); err != nil {
		return err
	}
	config := b.remote
	config.Prefix += "orgs/" + org + "/"
	recipe := Defaults()
	if o.Size != "" {
		recipe.Size = o.Size
	}
	profile := o.Profile
	if profile == "" {
		profile = "default"
	}
	base := o.Base
	if base == "" && o.Repo != "" {
		base = "main"
	}
	vm, _, err := store.restoreWithSync(ctx, o.Repo, base, profile, recipe, Sync{Store: store, Config: config, Remote: b.objects})
	if err != nil {
		return err
	}
	defer vm.Close()
	result, err := vm.Run(ctx, o.Run, nil)
	if err == nil && result.Code != 0 {
		return errors.New("runner: guest failed")
	}
	return err
}
