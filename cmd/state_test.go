package cmd

func fixedStateDirectory(root string) stateDirectory {
	return func() (string, error) { return root, nil }
}
