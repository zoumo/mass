package server

import "io"

func loadCoreYAMLForTest(path string, input io.Reader) (Config, error) {
	return loadConfig(path, input, "", "")
}
