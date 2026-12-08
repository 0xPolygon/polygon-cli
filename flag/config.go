package flag

import (
	"bytes"
	"encoding/csv"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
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

	// configEnvAnnotation names the environment variable a flag falls back
	// to. The config file leaves the flag alone while that variable is set.
	configEnvAnnotation = "polycli_config_env"
	// configExclusiveAnnotation lists groups of flags of which at most one
	// applies, in the same space-separated form as cobra's mutually exclusive
	// groups.
	configExclusiveAnnotation = "polycli_config_exclusive"
	// configSetAnnotation marks a flag whose value came from the config file.
	configSetAnnotation = "polycli_config_set"
	// cobraExclusiveAnnotation is where cobra records the groups passed to
	// MarkFlagsMutuallyExclusive.
	cobraExclusiveAnnotation = "cobra_annotation_mutually_exclusive"
	// cobraOneRequiredAnnotation and cobraRequiredTogetherAnnotation are where
	// cobra records the groups passed to MarkFlagsOneRequired and
	// MarkFlagsRequiredTogether. Cobra checks them with Changed.
	cobraOneRequiredAnnotation      = "cobra_annotation_one_required"
	cobraRequiredTogetherAnnotation = "cobra_annotation_required_if_others_set"
	// settingsSection is the top-level section holding settings for the config
	// file itself, and unknownKeysSetting chooses whether unknown keys are
	// errors (the default) or warnings.
	settingsSection    = ConfigFlag
	unknownKeysSetting = "unknown-keys"
	// mergeKey is YAML's merge key.
	mergeKey = "<<"
	// extensionPrefix marks keys that are ignored, so they can hold values
	// shared through YAML anchors, as in Compose files.
	extensionPrefix = "x-"
)

// Config is a parsed config file. Values keep the exact text written in the
// file, so YAML's typing never changes them: `fork-id: 01000000` stays
// "01000000" rather than becoming an octal number.
type Config struct {
	path string
	root *yaml.Node
	// warnUnknown skips unknown keys with a warning instead of failing, from
	// `config: {unknown-keys: warn}`. unknownSettings are the config section's
	// own unknown settings it skipped, reported with the other unknown keys.
	warnUnknown     bool
	unknownSettings []string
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
	root := resolve(doc.Content[0])
	if isNull(root) {
		return &Config{path: path}, nil
	}
	if root.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("config file %s must be a map of command names to settings", path)
	}
	cfg := &Config{path: path, root: root}
	if err := cfg.readSettings(); err != nil {
		return nil, fmt.Errorf("config file %s: %w", path, err)
	}
	return cfg, nil
}

// readSettings reads the top-level `config` section, which holds settings for
// the config file itself rather than flags. --config can't be set from the
// file, so the name can't clash with a flag.
func (c *Config) readSettings() error {
	settings, err := mapEntries(lookupKey(c.root, settingsSection), settingsSection)
	if err != nil {
		return err
	}
	if value, ok := settings[unknownKeysSetting]; ok {
		if value.Kind != yaml.ScalarNode || (value.Value != "error" && value.Value != "warn") {
			return fmt.Errorf("%s.%s must be error or warn", settingsSection, unknownKeysSetting)
		}
		c.warnUnknown = value.Value == "warn"
	}
	for _, key := range sortedKeys(settings) {
		if key == unknownKeysSetting || strings.HasPrefix(key, extensionPrefix) {
			continue
		}
		if !c.warnUnknown {
			return fmt.Errorf("unknown setting %s.%s", settingsSection, key)
		}
		c.unknownSettings = append(c.unknownSettings, qualified(settingsSection, key))
	}
	return nil
}

// lookupKey returns the value of key in a mapping node, following YAML merge
// keys like mapEntries does: a key written in the map wins over a merged one.
// It doesn't check for duplicates, which ApplyConfig reports.
func lookupKey(node *yaml.Node, key string) *yaml.Node {
	node = resolve(node)
	if node == nil || node.Kind != yaml.MappingNode {
		return nil
	}
	var merged []*yaml.Node
	for i := 0; i+1 < len(node.Content); i += 2 {
		switch node.Content[i].Value {
		case key:
			return node.Content[i+1]
		case mergeKey:
			value := resolve(node.Content[i+1])
			if value.Kind == yaml.SequenceNode {
				merged = append(merged, value.Content...)
			} else {
				merged = append(merged, value)
			}
		}
	}
	for _, m := range merged {
		if value := lookupKey(m, key); value != nil {
			return value
		}
	}
	return nil
}

// Path returns the config file's path.
func (c *Config) Path() string {
	return c.path
}

// SkipsConfig reports whether cmd runs without the config file: help and
// shell completion, which should keep working with a broken config file.
func SkipsConfig(cmd *cobra.Command) bool {
	for c := cmd; c != nil; c = c.Parent() {
		switch c.Name() {
		case "help", "completion", cobra.ShellCompRequestCmd, cobra.ShellCompNoDescRequestCmd:
			return true
		}
	}
	return false
}

// MarkConfigEnv records that the named flags fall back to the environment
// variable env, so the config file leaves them alone while it is set and the
// environment keeps precedence over the file.
func MarkConfigEnv(flags *pflag.FlagSet, env string, names ...string) {
	for _, name := range names {
		_ = flags.SetAnnotation(name, configEnvAnnotation, []string{env})
	}
}

// MarkConfigExclusive records that at most one of the named flags applies, as
// with mutually exclusive flags that a command checks itself. The config file
// leaves them all alone when one is given on the command line. Groups passed
// to cobra's MarkFlagsMutuallyExclusive are handled the same way.
func MarkConfigExclusive(flags *pflag.FlagSet, names ...string) {
	group := strings.Join(names, " ")
	for _, name := range names {
		f := flags.Lookup(name)
		if f == nil {
			continue
		}
		_ = flags.SetAnnotation(name, configExclusiveAnnotation, append(f.Annotations[configExclusiveAnnotation], group))
	}
}

// IsSet reports whether the named flag was given on the command line or set
// from the config file. Use it instead of Changed or Visit to tell whether the
// user chose a flag's value.
func IsSet(cmd *cobra.Command, name string) bool {
	f := cmd.Flag(name)
	if f == nil {
		return false
	}
	return f.Changed || len(f.Annotations[configSetAnnotation]) > 0
}

// ConfigSection returns the config file key path that holds cmd's own
// settings: the command path without the root command, joined by dots. For
// example, `polycli p2p sensor` reads the `p2p.sensor` section. The root
// command's settings are the top-level keys.
func ConfigSection(cmd *cobra.Command) string {
	path := strings.Fields(cmd.CommandPath())
	return strings.Join(path[1:], ".")
}

// ApplyConfig sets cmd's flags from the config file. It reads the top level,
// then each section on cmd's path (`p2p`, then `p2p.sensor`), so a section can
// set its command's persistent flags for every subcommand, and a deeper
// section wins.
//
// Values from the file replace the flags' defaults: they are not marked as
// given on the command line. So the command line wins, and so does a flag's
// environment variable, read through GetRPCURL, GetPrivateKey or declared with
// MarkConfigEnv. A value is also skipped when another flag of its mutually
// exclusive group was given on the command line, and setting two flags of one
// group in the file is an error. A required flag, or a flag in a group passed
// to MarkFlagsOneRequired or MarkFlagsRequiredTogether, set from the file
// counts as given. IsSet reports a flag set from the file as set.
//
// An empty list clears a list flag's default, warning if that default wasn't
// already empty, but doesn't
// count as choosing the flag: it isn't given, IsSet doesn't report it, and it
// doesn't conflict with its mutually exclusive group. A required list flag
// can't be given an empty list.
//
// Every key on the path must be a flag of that section's command or a
// subcommand's section, so a typo stops the command. Keys starting with "x-"
// are ignored, so they can hold values shared through YAML anchors. Duplicate
// keys are errors, and YAML aliases and merge keys are resolved.
func ApplyConfig(cmd *cobra.Command, cfg *Config) error {
	if cfg == nil || cfg.root == nil {
		return nil
	}

	var chain []*cobra.Command
	for c := cmd; c != nil; c = c.Parent() {
		chain = append([]*cobra.Command{c}, chain...)
	}

	values := map[string]*yaml.Node{}
	sections := map[string]string{}
	node := cfg.root
	unknown := append([]string{}, cfg.unknownSettings...)
	for i, c := range chain {
		section := ConfigSection(c)
		if i > 0 {
			entries, err := mapEntries(node, ConfigSection(chain[i-1]))
			if err != nil {
				return err
			}
			node = entries[c.Name()]
			if node == nil || isNull(node) {
				break
			}
			if node.Kind != yaml.MappingNode {
				return fmt.Errorf("config section %q must be a map of flag names to values", section)
			}
		}
		entries, err := mapEntries(node, section)
		if err != nil {
			return err
		}

		subcommands := map[string]bool{}
		for _, sub := range c.Commands() {
			subcommands[sub.Name()] = true
		}
		for _, key := range sortedKeys(entries) {
			value := entries[key]
			if strings.HasPrefix(key, extensionPrefix) || (i == 0 && key == settingsSection) {
				continue
			}
			if subcommands[key] && (value.Kind == yaml.MappingNode || isNull(value)) {
				continue
			}
			if key == ConfigFlag || (c.LocalFlags().Lookup(key) == nil && c.InheritedFlags().Lookup(key) == nil) {
				unknown = append(unknown, qualified(section, key))
				continue
			}
			if cmd.Flags().Lookup(key) == nil {
				continue
			}
			values[key] = value
			sections[key] = section
		}
	}
	if len(unknown) > 0 && cfg.warnUnknown {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "config file %s: ignoring unknown keys: %s\n", cfg.path, strings.Join(unknown, ", "))
	} else if len(unknown) > 0 {
		return fmt.Errorf("config file %s has unknown keys: %s", cfg.path, strings.Join(unknown, ", "))
	}

	flags := cmd.Flags()
	var apply []string
	for _, key := range sortedKeys(values) {
		f := flags.Lookup(key)
		if f.Changed || envSet(f) || exclusiveFlagChanged(flags, f) {
			continue
		}
		apply = append(apply, key)
	}
	if err := checkExclusive(flags, apply, values, sections); err != nil {
		return fmt.Errorf("config file %s %w", cfg.path, err)
	}
	for _, key := range apply {
		f := flags.Lookup(key)
		empty := isEmptyList(f, values[key])
		if empty && !isRequired(f) && len(f.Value.(pflag.SliceValue).GetSlice()) > 0 {
			// Legitimate (no --bootnodes when --discovery-dns finds peers, say)
			// but easy to render by accident, so clearing a default warns. An
			// empty default has nothing to clear, so that stays quiet.
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "config %s: empty list, so --%s has no values instead of its default %s\n", qualified(sections[key], key), f.Name, f.DefValue)
		}
		if err := setFlag(flags, f, values[key]); err != nil {
			return fmt.Errorf("config %s: %w", qualified(sections[key], key), err)
		}
		if f.Deprecated != "" && !mustCountAsGiven(f) && !empty {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Flag --%s has been deprecated, %s\n", f.Name, f.Deprecated)
		}
		if !isEmptyList(f, values[key]) {
			_ = flags.SetAnnotation(f.Name, configSetAnnotation, []string{"true"})
		}
	}
	return nil
}

func exclusiveGroups(f *pflag.Flag) []string {
	return append(append([]string{}, f.Annotations[cobraExclusiveAnnotation]...), f.Annotations[configExclusiveAnnotation]...)
}

// checkExclusive returns an error when keys holds two flags of one mutually
// exclusive group. A bool flag set to false doesn't count, as it chooses
// nothing.
func checkExclusive(flags *pflag.FlagSet, keys []string, values map[string]*yaml.Node, sections map[string]string) error {
	applied := map[string]bool{}
	for _, key := range keys {
		f := flags.Lookup(key)
		applied[key] = !isFalseBool(f, values[key]) && !isEmptyList(f, values[key])
	}
	for _, key := range keys {
		if !applied[key] {
			continue
		}
		for _, group := range exclusiveGroups(flags.Lookup(key)) {
			for _, name := range strings.Fields(group) {
				if name > key && applied[name] {
					return fmt.Errorf("sets both %s and %s, which are mutually exclusive", qualified(sections[key], key), qualified(sections[name], name))
				}
			}
		}
	}
	return nil
}

func qualified(section, key string) string {
	if section == "" {
		return key
	}
	return section + "." + key
}

func envSet(f *pflag.Flag) bool {
	env := f.Annotations[configEnvAnnotation]
	return len(env) > 0 && os.Getenv(env[0]) != ""
}

func exclusiveFlagChanged(flags *pflag.FlagSet, f *pflag.Flag) bool {
	for _, group := range exclusiveGroups(f) {
		for _, name := range strings.Fields(group) {
			if other := flags.Lookup(name); other != nil && other != f && other.Changed {
				return true
			}
		}
	}
	return false
}

// mapEntries returns a mapping node's keys and values, with aliases resolved
// and merge keys applied: keys written in the map win over merged ones. A null
// node has no entries. Duplicate keys are errors.
func mapEntries(node *yaml.Node, section string) (map[string]*yaml.Node, error) {
	node = resolve(node)
	if isNull(node) {
		return map[string]*yaml.Node{}, nil
	}
	if node.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("config section %q must be a map", section)
	}
	entries := map[string]*yaml.Node{}
	var merged []*yaml.Node
	for i := 0; i+1 < len(node.Content); i += 2 {
		key, value := node.Content[i].Value, resolve(node.Content[i+1])
		if key == mergeKey {
			if value.Kind == yaml.SequenceNode {
				for _, item := range value.Content {
					merged = append(merged, resolve(item))
				}
			} else {
				merged = append(merged, value)
			}
			continue
		}
		if _, ok := entries[key]; ok {
			return nil, fmt.Errorf("config file has %q twice in %s", key, sectionName(section))
		}
		entries[key] = value
	}
	for _, m := range merged {
		mergedEntries, err := mapEntries(m, section)
		if err != nil {
			return nil, err
		}
		for key, value := range mergedEntries {
			if _, ok := entries[key]; !ok {
				entries[key] = value
			}
		}
	}
	return entries, nil
}

func sectionName(section string) string {
	if section == "" {
		return "the top level"
	}
	return fmt.Sprintf("section %q", section)
}

func resolve(node *yaml.Node) *yaml.Node {
	for node != nil && node.Kind == yaml.AliasNode {
		node = node.Alias
	}
	return node
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// setFlag sets f from a config value. A list sets a slice flag to exactly its
// items. Values replace the flag's default without marking it as given on the
// command line, except for flags cobra checks as given: required flags and
// flags in a one-required or required-together group. An empty list clears a
// slice flag and is never marked as given.
func setFlag(flags *pflag.FlagSet, f *pflag.Flag, value *yaml.Node) error {
	set := f.Value.Set
	if mustCountAsGiven(f) {
		set = func(text string) error { return flags.Set(f.Name, text) }
	}

	switch value.Kind {
	case yaml.ScalarNode:
		if isNull(value) {
			return errors.New("has no value")
		}
		return set(value.Value)
	case yaml.SequenceNode:
		slice, ok := f.Value.(pflag.SliceValue)
		if !ok {
			return fmt.Errorf("is a list, but --%s takes a single value", f.Name)
		}
		if len(value.Content) == 0 {
			// Clears the default without marking the flag as given.
			if isRequired(f) {
				return fmt.Errorf("is an empty list, but --%s is required: give at least one item", f.Name)
			}
			return slice.Replace(nil)
		}
		for _, item := range value.Content {
			item = resolve(item)
			if item.Kind != yaml.ScalarNode || isNull(item) {
				return errors.New("list items must be values")
			}
			text := item.Value
			if f.Value.Type() == "stringSlice" {
				text = csvField(text)
			}
			if err := set(text); err != nil {
				return err
			}
		}
		return nil
	default:
		return errors.New("must be a value or a list, not a map")
	}
}

func isEmptyList(f *pflag.Flag, value *yaml.Node) bool {
	_, ok := f.Value.(pflag.SliceValue)
	return ok && value.Kind == yaml.SequenceNode && len(value.Content) == 0
}

func isRequired(f *pflag.Flag) bool {
	required := f.Annotations[cobra.BashCompOneRequiredFlag]
	return len(required) > 0 && required[0] == "true"
}

func mustCountAsGiven(f *pflag.Flag) bool {
	if isRequired(f) {
		return true
	}
	return len(f.Annotations[cobraOneRequiredAnnotation]) > 0 || len(f.Annotations[cobraRequiredTogetherAnnotation]) > 0
}

func isFalseBool(f *pflag.Flag, value *yaml.Node) bool {
	if f.Value.Type() != "bool" || value.Kind != yaml.ScalarNode {
		return false
	}
	b, err := strconv.ParseBool(value.Value)
	return err == nil && !b
}

func isNull(node *yaml.Node) bool {
	return node == nil || (node.Kind == yaml.ScalarNode && node.Tag == "!!null")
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
