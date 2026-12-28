package cmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"

	"github.com/devdimensionlab/plybuild/internal/canonicaljson"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/devdimensionlab/plybuild/internal/workspacedef"
	"github.com/spf13/cobra"
)

func newAgentProfileCommand(s profileRuntime) *cobra.Command {
	var file string
	c := &cobra.Command{Use: "profile", Short: "Manage and select workspace agent profiles"}
	ws := s.messages.register.workspace
	save := &cobra.Command{Use: "save --file <profile.json>", Short: "Save a named set of defined agents", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		raw, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		if _, err = canonicaljson.DecodeStrict(raw); err != nil {
			return err
		}
		var p workspacedef.Profile
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err = dec.Decode(&p); err != nil {
			return err
		}
		return updateProfiles(ws, func(d *workspacedef.Definitions) (bool, error) { return d.SaveProfile(p) })
	}}
	save.Flags().StringVar(&file, "file", "", "profile JSON file")
	remove := &cobra.Command{Use: "remove <id>", Short: "Remove a profile", Args: cobra.ExactArgs(1), RunE: func(_ *cobra.Command, args []string) error {
		return updateProfiles(ws, func(d *workspacedef.Definitions) (bool, error) { return d.RemoveProfile(args[0]) })
	}}
	list := &cobra.Command{Use: "list", Short: "List workspace profiles", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		_, d, err := agentDefinitions(ws)
		if err != nil {
			return err
		}
		profiles := d.Profiles
		if profiles == nil {
			profiles = []workspacedef.Profile{}
		}
		return writeAssignmentJSON(cmd.OutOrStdout(), profiles)
	}}
	show := &cobra.Command{Use: "show <id>", Short: "Show a workspace profile", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		_, d, err := agentDefinitions(ws)
		if err != nil {
			return err
		}
		p, err := d.Profile(args[0])
		if err != nil {
			return err
		}
		return writeAssignmentJSON(cmd.OutOrStdout(), p)
	}}
	var cont bool
	use := &cobra.Command{Use: "use [id]", Short: "Select a profile and switch its agents in the background", Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		store, err := s.store()
		if err != nil {
			return err
		}
		if cont && len(args) == 0 {
			return s.run(cmd, store)
		}
		if cont || len(args) != 1 {
			return fmt.Errorf("give a profile id or --continue")
		}
		return s.use(cmd, store, args[0])
	}}
	use.Flags().BoolVar(&cont, "continue", false, "continue the workspace's pending switch")
	status := &cobra.Command{Use: "status", Short: "Read the active profile, from the last completed switch, and the latest switch", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		store, err := s.store()
		if err != nil {
			return err
		}
		state, err := store.status()
		if err != nil {
			return err
		}
		return writeAssignmentJSON(cmd.OutOrStdout(), state)
	}}
	for _, read := range []*cobra.Command{list, show, use, status} {
		format := read.Flags().String("format", "json", "output format (json)")
		read.PreRunE = func(_ *cobra.Command, _ []string) error {
			if *format != "json" {
				return fmt.Errorf("profiles support --format json")
			}
			return nil
		}
	}
	c.AddCommand(save, remove, list, show, use, status)
	return c
}

func updateProfiles(ws workspace.Dependencies, mutate func(*workspacedef.Definitions) (bool, error)) error {
	root, err := workspace.ObserveContaining(ws)
	if err != nil {
		return err
	}
	_, err = workspacedef.Apply(root.Root, mutate, func(workspacedef.Definitions) error { return nil })
	return err
}
