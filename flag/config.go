package flag

import (
	"bytes"
	"encoding/csv"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"go.yaml.in/yaml/v3"
)

const (
	// ConfigFlag is the flag naming the config file. It cannot be set from the
	// config file itself.
	ConfigFlag = "config"
	// DefaultConfigFile is read from the home directory when --config is not
	// given.
	DefaultConfigFile = ".polygon-cli.yaml"

	// fromConfigAnnotation marks a flag that ApplyConfig set from the config
	// file, so getValue can still prefer the flag's environment variable.
	fromConfigAnnotation = "polycli_from_config"
)

// Config is a parsed config file. Values keep the exact text written in the
// file, so YAML's typing never changes them: `fork-id: 01000000` stays
// "01000000" rather than becoming an octal number.
type Config struct {
	path string
	root *yaml.Node
}

// LoadConfig reads the config file at path, or the default config file in the
// home directory when path is empty. A missing default file is not an error
// and gives a nil Config; a missing explicit file, an unreadable file or
// invalid YAML is.
func LoadConfig(path string) (*Config, error) {
	explicit := path != ""
	if !explicit {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, nil
		}
		path = filepath.Join(home, DefaultConfigFile)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		if !explicit && errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("reading config file: %w", err)
	}

	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("parsing config file %s: %w", path, err)
	}
	if len(doc.Content) == 0 {
		return &Config{path: path}, nil
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("config file %s must be a map of command names to settings", path)
	}
	return &Config{path: path, root: root}, nil
}

// Path returns the config file's path.
func (c *Config) Path() string {
	return c.path
}

// ConfigSection returns the config file key path that holds cmd's settings:
// the command path without the root command, joined by dots. For example,
// `polycli p2p sensor` reads the `p2p.sensor` section. The root command has no
// section.
func ConfigSection(cmd *cobra.Command) string {
	return strings.Join(sectionPath(cmd), ".")
}

func sectionPath(cmd *cobra.Command) []string {
	path := strings.Fields(cmd.CommandPath())
	if len(path) <= 1 {
		return nil
	}
	return path[1:]
}

// ApplyConfig sets cmd's flags from its section of the config file. A flag
// given on the command line keeps its value. A flag read through GetRPCURL or
// GetPrivateKey still prefers its environment variable over the file. So the
// precedence is command line, then environment, then config file, then the
// flag's default.
//
// Keys are flag names without the leading dashes. A key naming one of cmd's
// subcommands, with a map as its value, is that subcommand's section and is
// skipped. Any other key that is not one of cmd's flags is an error, so a typo
// is not silently ignored.
func ApplyConfig(cmd *cobra.Command, cfg *Config) error {
	if cfg == nil || cfg.root == nil {
		return nil
	}
	path := sectionPath(cmd)
	if len(path) == 0 {
		return nil
	}
	section := ConfigSection(cmd)

	node := cfg.root
	for _, name := range path {
		node = mappingValue(node, name)
		if node == nil {
			return nil
		}
		if node.Kind != yaml.MappingNode {
			return fmt.Errorf("config section %q must be a map of flag names to values", section)
		}
	}

	subcommands := map[string]bool{}
	for _, sub := range cmd.Commands() {
		subcommands[sub.Name()] = true
	}

	flags := cmd.Flags()
	var unknown []string
	for i := 0; i+1 < len(node.Content); i += 2 {
		key, value := node.Content[i].Value, node.Content[i+1]
		if subcommands[key] && value.Kind == yaml.MappingNode {
			continue
		}
		f := flags.Lookup(key)
		if f == nil || key == ConfigFlag {
			unknown = append(unknown, key)
			continue
		}
		if f.Changed {
			continue
		}
		if err := setFlag(flags, f, value); err != nil {
			return fmt.Errorf("config %s.%s: %w", section, key, err)
		}
		if f.Annotations == nil {
			f.Annotations = map[string][]string{}
		}
		f.Annotations[fromConfigAnnotation] = []string{"true"}
	}
	if len(unknown) > 0 {
		return fmt.Errorf("config section %q has unknown keys: %s", section, strings.Join(unknown, ", "))
	}
	return nil
}

// setFromConfig reports whether ApplyConfig set f from the config file.
func setFromConfig(f *pflag.Flag) bool {
	_, ok := f.Annotations[fromConfigAnnotation]
	return ok
}

func mappingValue(node *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value == key {
			return node.Content[i+1]
		}
	}
	return nil
}

// setFlag sets f from a config value through the flag set, as the command
// line would. A list sets a slice flag to exactly its items.
func setFlag(flags *pflag.FlagSet, f *pflag.Flag, value *yaml.Node) error {
	switch value.Kind {
	case yaml.ScalarNode:
		if isNull(value) {
			return errors.New("has no value")
		}
		return flags.Set(f.Name, value.Value)
	case yaml.SequenceNode:
		if _, ok := f.Value.(pflag.SliceValue); !ok {
			return fmt.Errorf("is a list, but --%s takes a single value", f.Name)
		}
		if len(value.Content) == 0 {
			return errors.New("is an empty list; remove the key to keep the default")
		}
		for _, item := range value.Content {
			if item.Kind != yaml.ScalarNode || isNull(item) {
				return errors.New("list items must be values")
			}
			text := item.Value
			if f.Value.Type() == "stringSlice" {
				text = csvField(text)
			}
			if err := flags.Set(f.Name, text); err != nil {
				return err
			}
		}
		return nil
	default:
		return errors.New("must be a value or a list, not a map")
	}
}

func isNull(node *yaml.Node) bool {
	return node.Tag == "!!null"
}

// csvField quotes s as a single CSV field, since a string slice flag splits
// each value it is given as CSV.
func csvField(s string) string {
	var buf bytes.Buffer
	w := csv.NewWriter(&buf)
	_ = w.Write([]string{s})
	w.Flush()
	return strings.TrimSuffix(buf.String(), "\n")
}
