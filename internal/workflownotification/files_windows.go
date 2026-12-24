//go:build windows

package workflownotification

import "os"

func unsupported() error {
	return fail(1, "unsupported_platform", "Notification storage requires a supported Unix filesystem.")
}
func openDirectory(string) (*os.File, error)               { return nil, unsupported() }
func readFile(string, int64, bool) ([]byte, error)         { return nil, unsupported() }
func readCredentialFile(string, int64) ([]byte, error)     { return nil, unsupported() }
func readAt(*os.File, string, int64, bool) ([]byte, error) { return nil, unsupported() }
func stateDirectory(string, bool) (*os.File, error)        { return nil, unsupported() }
func lockState(*os.File) (func(), error)                   { return nil, unsupported() }
func writePrivateStateFile(*os.File, string, []byte) error { return unsupported() }

func bindRoot(*os.File, string, string) error { return unsupported() }

func createPrivateFile(*os.File, string, []byte, error) error { return unsupported() }

func walkDirectory(string, bool) (*os.File, error) { return nil, unsupported() }
