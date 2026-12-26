package system

import "github.com/RamonEspinosa/homerun/internal/network/root"

func describeNetwork() string { return root.Describe() }

func networkDown() error { return root.NetDown() }
