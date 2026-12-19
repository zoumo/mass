package subcommand

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"go.yaml.in/yaml/v3"
	"golang.org/x/sys/unix"

	"github.com/zoumo/mass/superagent/triggers/pkg"
)

const (
	composeDefaultRoot = "~/.mass/superagent"
	coreDataField      = "core.dataDir"
	routerField        = "core.sessions.router.workspace"
	githubStateField   = "triggers.github.stateFile"
	exporterStateField = "exporter.stateFile"
	composeGitHubState = "trigger-state/github.sqlite"
)

var composeCoreStateEntries = [...]string{
	"core.sqlite", "core.sqlite-wal", "core.sqlite-shm", "core.sqlite-journal",
	".core.lock", "credentials", "mcp-files", "massd",
}

type composePaths struct {
	root    string
	outputs []composeOutputPath
}

type composeOutputPath struct {
	field, path, oldPath string
	file                 bool
}

func composePathValue(node *yaml.Node, field string) (string, error) {
	if node == nil {
		return "", nil
	}
	if node.Kind != yaml.ScalarNode || node.ShortTag() != "!!str" || strings.TrimSpace(node.Value) == "" || strings.ContainsRune(node.Value, 0) {
		return "", fmt.Errorf("%s: must be a non-empty path string", field)
	}
	return node.Value, nil
}

func composeMappingValue(node *yaml.Node, key string) *yaml.Node {
	if node == nil || node.Kind != yaml.MappingNode {
		return nil
	}
	for index := 0; index < len(node.Content); index += 2 {
		if strings.EqualFold(node.Content[index].Value, key) {
			return node.Content[index+1]
		}
	}
	return nil
}

func setComposePath(node *yaml.Node, key, value string) {
	for index := 0; index < len(node.Content); index += 2 {
		if strings.EqualFold(node.Content[index].Value, key) {
			node.Content[index].Value = key
			node.Content[index+1] = &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value}
			return
		}
	}
	node.Content = append(node.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: key},
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value})
}

func composeMapping(node *yaml.Node, key, field string) (*yaml.Node, error) {
	mapping := composeMappingValue(node, key)
	if mapping == nil {
		mapping = &yaml.Node{Kind: yaml.MappingNode}
		node.Content = append(node.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: key}, mapping)
	}
	if mapping.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("%s must be a mapping", field)
	}
	return mapping, nil
}

func resolveComposeSetting(base, field, value string) (string, error) {
	switch {
	case value == "~" || strings.HasPrefix(value, "~/"):
		home, err := os.UserHomeDir()
		if err != nil || !filepath.IsAbs(home) {
			return "", fmt.Errorf("%s: cannot resolve an absolute home directory", field)
		}
		return filepath.Join(home, strings.TrimPrefix(value[1:], "/")), nil
	case strings.HasPrefix(value, "~"):
		return "", fmt.Errorf("%s: use ~ or ~/ to refer to the home directory", field)
	case filepath.IsAbs(value):
		return filepath.Clean(value), nil
	default:
		return filepath.Join(base, value), nil
	}
}

func (c *composeConfig) resolvePaths(configPath string) (composePaths, error) {
	var paths composePaths
	absolute, err := filepath.Abs(configPath)
	if err != nil {
		return paths, errors.New("cannot resolve Compose configuration path")
	}
	base := filepath.Dir(absolute)
	root := c.rootDir
	if root == "" {
		root = composeDefaultRoot
	}
	paths.root, err = resolveComposeSetting(base, "rootDir", root)
	if err != nil {
		return paths, err
	}
	resolve := func(field, explicit, suffix, oldPath string, file bool) (string, error) {
		output := composeOutputPath{field: field, file: file}
		if explicit == "" {
			output.path = filepath.Join(paths.root, suffix)
			output.oldPath = oldPath
		} else {
			if file {
				name := filepath.Base(explicit)
				if strings.HasSuffix(explicit, string(filepath.Separator)) || name == "." || name == ".." || explicit == "~" {
					return "", fmt.Errorf("%s: must name a state file", field)
				}
			}
			resolved, err := resolveComposeSetting(base, field, explicit)
			if err != nil {
				return "", err
			}
			output.path = resolved
		}
		paths.outputs = append(paths.outputs, output)
		return output.path, nil
	}

	var coreDocument yaml.Node
	if err := yaml.Unmarshal(c.core, &coreDocument); err != nil {
		return paths, errors.New("cannot read core configuration")
	}
	coreNode := coreDocument.Content[0]
	rawData, err := composePathValue(composeMappingValue(coreNode, "dataDir"), coreDataField)
	if err != nil {
		return paths, err
	}
	oldData := rawData
	if oldData == "" {
		oldData = "superagent-core-data"
	}
	if !filepath.IsAbs(oldData) {
		oldData = filepath.Join(base, oldData)
	}
	data, err := resolve(coreDataField, rawData, "data", oldData, false)
	if err != nil {
		return paths, err
	}
	setComposePath(coreNode, "dataDir", data)
	sessions, err := composeMapping(coreNode, "sessions", "core.sessions")
	if err != nil {
		return paths, err
	}
	router, err := composeMapping(sessions, "router", "core.sessions.router")
	if err != nil {
		return paths, err
	}
	rawRouter, err := composePathValue(composeMappingValue(router, "workspace"), routerField)
	if err != nil {
		return paths, err
	}
	workspace, err := resolve(routerField, rawRouter, "router-workspace", filepath.Join(oldData, "router-workspace"), false)
	if err != nil {
		return paths, err
	}
	setComposePath(router, "workspace", workspace)
	c.core, err = yaml.Marshal(&coreDocument)
	if err != nil {
		return paths, errors.New("cannot encode resolved core configuration")
	}

	if section, present := c.triggers[triggers.GitHub]; present {
		var document yaml.Node
		if err := yaml.Unmarshal(section, &document); err != nil {
			return paths, errors.New("cannot read triggers.github configuration")
		}
		github := document.Content[0]
		rawState, err := composePathValue(composeMappingValue(github, "stateFile"), githubStateField)
		if err != nil {
			return paths, err
		}
		state, err := resolve(githubStateField, rawState, composeGitHubState, filepath.Join(base, composeGitHubState), true)
		if err != nil {
			return paths, err
		}
		setComposePath(github, "stateFile", state)
		c.triggers[triggers.GitHub], err = yaml.Marshal(&document)
		if err != nil {
			return paths, errors.New("cannot encode resolved triggers.github configuration")
		}
	}
	if c.exporter != nil {
		c.exporter.StateFile, err = resolve(exporterStateField, c.exporter.StateFile, composeExporterState, filepath.Join(base, composeExporterState), true)
		if err != nil {
			return paths, err
		}
	}
	return paths, nil
}

func (p composePaths) prepare(configPath string) error {
	root, err := resolveComposePath(p.root)
	if err != nil {
		return composePathError("rootDir", "cannot resolve directory", err)
	}
	if err := checkComposeDirectory(root, false); err != nil {
		return composePathError("rootDir", "cannot use directory", err)
	}
	known := map[string]string{}
	for _, output := range p.outputs {
		if err := output.check(p.root, root); err != nil {
			return err
		}
		known[output.field] = output.path
	}
	data := known[coreDataField]
	if err := checkComposeCorePaths(configPath, data, known[routerField]); err != nil {
		return err
	}
	for _, output := range p.outputs {
		dir := output.directory()
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return composePathError(output.field, "cannot create directory", err)
		}
	}
	return nil
}

func (p composeOutputPath) directory() string {
	if p.file {
		return filepath.Dir(p.path)
	}
	return p.path
}

func (p composeOutputPath) check(logicalRoot, root string) error {
	physical, err := resolveComposePath(p.path)
	if err != nil {
		return composePathError(p.field, "cannot resolve path", err)
	}
	if p.oldPath != "" {
		if err := p.checkDefault(logicalRoot, root, physical); err != nil {
			return err
		}
	}
	if err := checkComposeDirectory(p.directory(), true); err != nil {
		return composePathError(p.field, "cannot use directory", err)
	}
	if p.file {
		for _, suffix := range composeSQLiteSuffixes {
			file := p.path + suffix
			info, err := os.Lstat(file)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return composePathError(p.field, "cannot inspect state files", err)
			}
			if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 || info.Sys().(*syscall.Stat_t).Nlink != 1 {
				return fmt.Errorf("%s: existing state files must be private regular files without links", p.field)
			}
			if err := unix.Access(file, unix.R_OK|unix.W_OK); err != nil {
				return composePathError(p.field, "cannot read or write state files", err)
			}
		}
	} else if p.field == coreDataField {
		if info, err := os.Lstat(p.path); err == nil && !info.IsDir() {
			return fmt.Errorf("%s: must be a directory without a symlink at that path", p.field)
		}
	}
	return nil
}

func (p composeOutputPath) checkDefault(logicalRoot, root, physical string) error {
	for current := p.path; current != logicalRoot; current = filepath.Dir(current) {
		resolved, err := resolveComposePath(current)
		if err != nil {
			return composePathError(p.field, "cannot resolve path", err)
		}
		if !composePathWithin(root, resolved) {
			return fmt.Errorf("%s: derived path escapes rootDir", p.field)
		}
	}
	oldPhysical, err := resolveComposePath(p.oldPath)
	if err != nil {
		return composePathError(p.field, "cannot inspect previous default", err)
	}
	if physical == oldPhysical {
		return nil
	}
	var evidence []string
	switch p.field {
	case coreDataField:
		for _, name := range composeCoreStateEntries {
			evidence = append(evidence, filepath.Join(p.oldPath, name))
		}
	case routerField:
		evidence = []string{p.oldPath}
	default:
		for _, suffix := range composeSQLiteSuffixes {
			evidence = append(evidence, p.oldPath+suffix)
		}
	}
	for _, file := range evidence {
		if _, err := os.Lstat(file); err == nil {
			return fmt.Errorf("%s: previous default contains state; explicitly configure %q to keep it", p.field, p.oldPath)
		} else if !errors.Is(err, os.ErrNotExist) {
			return composePathError(p.field, "cannot inspect previous default", err)
		}
	}
	return nil
}

func checkComposeDirectory(path string, writable bool) error {
	for current := path; ; current = filepath.Dir(current) {
		info, err := os.Stat(current)
		if err == nil {
			if !info.IsDir() {
				return syscall.ENOTDIR
			}
			if writable {
				return unix.Access(current, unix.R_OK|unix.W_OK|unix.X_OK)
			}
			return nil
		}
		if !errors.Is(err, os.ErrNotExist) || current == filepath.Dir(current) {
			return err
		}
	}
}

func composePathWithin(parent, child string) bool {
	relative, err := filepath.Rel(parent, child)
	return err == nil && relative != "." && filepath.IsLocal(relative)
}

func composePathError(field, detail string, err error) error {
	if osError, ok := errors.AsType[*os.PathError](err); ok {
		err = osError.Err
	}
	return fmt.Errorf("%s: %s: %w", field, detail, err)
}

func checkComposeCorePaths(configPath, data, workspace string) error {
	reserved := map[string]string{}
	if err := reserveComposePath(reserved, configPath, "Compose configuration"); err != nil {
		return err
	}
	if err := reserveComposePath(reserved, data, coreDataField); err != nil {
		return err
	}
	physicalData, err := resolveComposePath(data)
	if err != nil {
		return composePathError(coreDataField, "cannot resolve directory", err)
	}
	physicalWorkspace, err := resolveComposePath(workspace)
	if err != nil {
		return composePathError(routerField, "cannot resolve directory", err)
	}
	if physicalData == physicalWorkspace {
		return fmt.Errorf("%s: overlaps %s", routerField, coreDataField)
	}
	if composePathWithin(physicalData, physicalWorkspace) {
		child, err := filepath.Rel(physicalData, physicalWorkspace)
		if err != nil {
			return composePathError(routerField, "cannot resolve relative directory", err)
		}
		top, _, _ := strings.Cut(child, string(filepath.Separator))
		if slices.Contains(composeCoreStateEntries[:], top) {
			return fmt.Errorf("%s: overlaps a reserved %s path", routerField, coreDataField)
		}
	}
	if relative, err := filepath.Rel(data, workspace); err == nil && filepath.IsLocal(relative) {
		current := data
		for part := range strings.SplitSeq(relative, string(filepath.Separator)) {
			current = filepath.Join(current, part)
			if info, err := os.Lstat(current); err == nil && !info.IsDir() {
				return fmt.Errorf("%s: directories under %s cannot be symlinks", routerField, coreDataField)
			}
		}
	}
	return nil
}
