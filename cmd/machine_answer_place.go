package cmd

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/devdimensionlab/plybuild/internal/atomicfile"
	"github.com/spf13/cobra"
)

const (
	answerPlaceTerminal = "terminal"
	answerPlacePlyapp   = "plyapp"
	answerPlaceFile     = ".config/ply/answer-place"
)

type answerPlace struct {
	Value string `json:"value"`
	Set   bool   `json:"set"`
}

func newAnswerPlaceCommand() *cobra.Command {
	group := &cobra.Command{
		Use:   "answer-place",
		Short: "Manage where the owner answers on this machine",
		Long:  "Store where the owner answers on this machine in ~/" + answerPlaceFile + ". When the file is absent, the owner answers in " + answerPlacePlyapp + ".",
		Args:  cobra.NoArgs,
	}
	set := &cobra.Command{
		Use:   "set <" + answerPlaceTerminal + "|" + answerPlacePlyapp + ">",
		Short: "Set where the owner answers",
		Args:  cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			value := args[0]
			if !validAnswerPlace(value) {
				return fmt.Errorf("answer place must be %s or %s", answerPlaceTerminal, answerPlacePlyapp)
			}
			path, err := answerPlacePath()
			if err != nil {
				return err
			}
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				return err
			}
			if err := atomicfile.Replace(path, []byte(value+"\n"), 0600); err != nil {
				return err
			}
			_, err = fmt.Fprintln(c.OutOrStdout(), value)
			return err
		},
	}
	format := "text"
	show := &cobra.Command{
		Use:   "show",
		Short: "Show where the owner answers and whether it was set",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			if err := checkFormat(format); err != nil {
				return err
			}
			result, err := readAnswerPlace()
			if err != nil {
				return err
			}
			text := result.Value
			if !result.Set {
				text += " (default)"
			}
			return writeMachine(c.OutOrStdout(), format, result, text)
		},
	}
	show.Flags().StringVar(&format, "format", "text", "output format (text or json)")
	group.AddCommand(set, show)
	return group
}

func answerPlacePath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, filepath.FromSlash(answerPlaceFile)), nil
}

func readAnswerPlace() (answerPlace, error) {
	path, err := answerPlacePath()
	if err != nil {
		return answerPlace{}, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return answerPlace{Value: answerPlacePlyapp}, nil
	}
	if err != nil {
		return answerPlace{}, err
	}
	value := strings.TrimSuffix(string(data), "\n")
	if !validAnswerPlace(value) {
		return answerPlace{}, fmt.Errorf("invalid answer place in %s: run ply machine answer-place set <%s|%s>", path, answerPlaceTerminal, answerPlacePlyapp)
	}
	return answerPlace{Value: value, Set: true}, nil
}

func validAnswerPlace(value string) bool {
	return value == answerPlaceTerminal || value == answerPlacePlyapp
}
