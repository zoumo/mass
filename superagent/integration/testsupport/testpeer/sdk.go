package testpeer

import (
	"fmt"
	"os"

	"golang.org/x/mod/modfile"
)

const SDKModulePath = "github.com/zoumo/agent-sdk-go"

func ReadSDKVersion(goMod string) (string, error) {
	data, err := os.ReadFile(goMod)
	if err != nil {
		return "", fmt.Errorf("read MASS SDK pin: %w", err)
	}
	file, err := modfile.Parse(goMod, data, nil)
	if err != nil {
		return "", fmt.Errorf("parse MASS SDK pin: %w", err)
	}
	for _, replace := range file.Replace {
		if replace.Old.Path == SDKModulePath {
			return "", fmt.Errorf("%s: SDK module %s must not be replaced", goMod, SDKModulePath)
		}
	}
	for _, dependency := range file.Require {
		if dependency.Mod.Path == SDKModulePath {
			return dependency.Mod.Version, nil
		}
	}
	return "", fmt.Errorf("%s: missing require for SDK module %s", goMod, SDKModulePath)
}
