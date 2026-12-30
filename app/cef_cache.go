package main

import "path/filepath"

func prepareCEFProfile(root string) string {
	if root == "" {
		return ""
	}
	return cefProfilePath(root, filepath.Join(root, "workspace-profile"))
}
