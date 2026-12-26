// Package network starts job VMs so that they reach the internet and nothing
// else. docs/network-interface.md describes the seam.
//
// The network and the VM's process belong together: the production version puts
// Firecracker in a jail as another user, which only the part with those rights
// can start, watch and stop.
package network

import (
	"context"
	"errors"
	"net/netip"
	"time"
)

// Network runs VMs behind the block. IDs are chosen by the caller: up to 20
// lowercase letters, digits and dashes. All methods may be called at once for
// different VMs.
type Network interface {
	// Name says what blocks the network, for people.
	Name() string
	// Ready reports why a VM cannot be started behind an intact block now, or
	// nil. It is called often, so it must be quick.
	Ready(ctx context.Context) error
	// Allow reports why jobs of this "owner/repo" or "org" may not use this
	// network, or nil.
	Allow(target string) error
	// Reserve sets aside a link and an empty folder for a VM. ErrFull means
	// that every link is taken.
	Reserve(ctx context.Context, id string) (Place, error)
	// Start runs Firecracker in the reserved place. It must check the block
	// again and refuse if it is not intact. The process must survive the end of
	// the caller's own process.
	Start(ctx context.Context, vm VM) error
	// Wait blocks until the VM's process has ended or ctx ends; the error is
	// ctx's. It works for VMs from before a restart. An ID without a process
	// has ended.
	Wait(ctx context.Context, id string) error
	// Remove ends the VM's process if it still runs, waits for its end, deletes
	// the folder and frees the link. Nothing there is fine.
	Remove(ctx context.Context, id string) error
	// List returns the IDs of all places, including those of an earlier run.
	List(ctx context.Context) ([]string, error)
}

// Versioned is a Network whose installed parts can be replaced while VMs run. A VM
// keeps what it was started with.
type Versioned interface {
	// Version is another one after the parts were replaced. It is called often.
	Version() string
}

// ErrFull means that no link is free.
var ErrFull = errors.New("all network links are in use")

// Place is what Reserve sets aside.
type Place struct {
	// Dir is the VM's folder. The caller writes config.json and disk files
	// there, and later connects to v.sock in it. See the document for the names.
	Dir  string
	Link Link
}

// Link is the VM's side of the network. The caller puts it in the Firecracker
// configuration and the kernel arguments.
type Link struct {
	Device  string // tap device
	MAC     string // empty: Firecracker picks one
	Guest   netip.Prefix
	Gateway netip.Addr
	DNS     []netip.Addr // public resolvers, one or two
}

// VM is what Start needs to know beyond the files in the folder.
type VM struct {
	ID string
	// Checked files, shared by all VMs and never changed by one. Start makes
	// the last two appear in the folder as vmlinux and rootfs.img.
	Firecracker, Kernel, RootFS string
	// Runner, if not empty, is another such file, which appears as runner.img.
	Runner         string
	CPUs, MemoryMB int
	// Public is set for a VM that tests the block: it is the public address that
	// the test tries. Start must block it first, or fail, without a lookup of its
	// own. For all other VMs, Start finds the address out itself.
	Public netip.Addr
	// Lifetime is the time after which the VM must be ended even if the caller
	// is not running.
	Lifetime time.Duration
	// ConsoleBytes caps console.log; what comes after is dropped.
	ConsoleBytes int64
}

// Missing is the network of a machine that has none. Nothing can start.
type Missing struct{}

var errMissing = errors.New("the network block that keeps jobs away from this machine and the home network is not installed")

func (Missing) Name() string                                   { return "no network block" }
func (Missing) Ready(context.Context) error                    { return errMissing }
func (Missing) Allow(string) error                             { return errMissing }
func (Missing) Reserve(context.Context, string) (Place, error) { return Place{}, errMissing }
func (Missing) Start(context.Context, VM) error                { return errMissing }
func (Missing) Wait(context.Context, string) error             { return nil }
func (Missing) Remove(context.Context, string) error           { return nil }
func (Missing) List(context.Context) ([]string, error)         { return nil, nil }

var _ Network = Missing{}
