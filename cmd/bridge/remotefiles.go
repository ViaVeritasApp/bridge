package main

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"bridge/internal/fileops"
)

// remoteFilesCommand is the file helper the service starts, as the account
// sessions run as, for each file operation or transfer: one request on its
// standard input, its answer on its standard output.
func remoteFilesCommand() *cobra.Command {
	return &cobra.Command{
		Use:    fileops.HelperCommand,
		Short:  "Carry out one file operation for the service (internal; the service starts it)",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			if err := fileops.RunHelper(); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			return nil
		},
	}
}
