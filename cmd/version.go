package cmd

import (
	"encoding/json"
	"fmt"

	"github.com/devdimensionlab/plybuild/internal/buildinfo"
	"github.com/spf13/cobra"
)

func newVersionCommand() *cobra.Command {
	format := "text"
	c := &cobra.Command{Use: "version", Short: "Identify this executable without reading a workspace", Args: cobra.NoArgs,
		Long:              "Print the version, <UTC build date YYYY.MM.DD>-<commit[:7]> with -dirty for a changed checkout, or dev for a build without the build system.\n--format json prints PlyExecutable@1 with the full commit, built_at, dirty, os, arch, sha256 and registry_formats.",
		PersistentPreRunE: func(*cobra.Command, []string) error { return nil },
		RunE: func(c *cobra.Command, _ []string) error {
			if format != "text" && format != "json" {
				return fmt.Errorf("format must be text or json")
			}
			i, err := buildinfo.Current()
			if err != nil {
				return err
			}
			if format == "json" {
				return json.NewEncoder(c.OutOrStdout()).Encode(i)
			}
			_, err = fmt.Fprintln(c.OutOrStdout(), i.Version)
			return err
		}}
	c.Flags().StringVar(&format, "format", "text", "output format (text or json)")
	return c
}

func init() { RootCmd.AddCommand(newVersionCommand()) }
