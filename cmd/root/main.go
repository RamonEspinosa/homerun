//go:build linux

// The only program that keeps root rights after setup. systemd starts it;
// people have no reason to.
package main

import (
	"context"
	"fmt"
	"os"
	"strconv"

	"github.com/RamonEspinosa/homerun/internal/network/block"
	"github.com/RamonEspinosa/homerun/internal/network/root"
)

func main() {
	if err := do(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func do(args []string) error {
	// The usual search path has folders that some systems let others change.
	if err := os.Setenv("PATH", "/usr/sbin:/usr/bin:/sbin:/bin"); err != nil {
		return err
	}
	switch {
	case len(args) == 1 && args[0] == "net-up":
		return root.NetUp()
	case len(args) == 1 && args[0] == "net-down":
		return root.NetDown()
	case len(args) == 1 && args[0] == "watch":
		return root.Watch(context.Background())
	case len(args) == 1 && args[0] == "serve":
		return root.Serve(os.Stdin, os.Stdout)
	case len(args) == 2 && args[0] == "vm-ended":
		slot, err := strconv.Atoi(args[1])
		if err != nil {
			return err
		}
		return root.VMEnded(block.Slot(slot))
	case len(args) == 4 && args[0] == "vm":
		slot, err := strconv.Atoi(args[1])
		if err != nil {
			return err
		}
		console, err := strconv.ParseInt(args[3], 10, 64)
		if err != nil {
			return err
		}
		return root.VM(block.Slot(slot), args[2], console)
	}
	return fmt.Errorf("usage: %s net-up | net-down | watch | serve | vm SLOT ID CONSOLE_BYTES | vm-ended SLOT", os.Args[0])
}
