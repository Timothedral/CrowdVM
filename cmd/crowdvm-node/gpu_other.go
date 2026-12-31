//go:build !linux

package main

import "github.com/spf13/cobra"

func addGPU(*cobra.Command) {} // needs VFIO
