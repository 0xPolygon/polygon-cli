package flag

import (
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/spf13/viper"
)

// ConfigFlag is the flag naming the config file. It cannot be set from the
// config file itself.
const ConfigFlag = "config"

// envFallbacks maps the flags that fall back to an environment variable, through
// getValue, to that variable. When it is set the config file leaves the flag
// alone, so the environment still takes precedence over the file.
var envFallbacks = map[string]string{
	RPCURL:     RPCURLEnvVar,
	PrivateKey: PrivateKeyEnvVar,
}

// ConfigSection returns the config file key that holds cmd's settings: the
// command path without the root command, joined by dots. For example,
// `polycli p2p sensor` reads the `p2p.sensor` section. The root command has no
// section.
func ConfigSection(cmd *cobra.Command) string {
	path := strings.Fields(cmd.CommandPath())
	if len(path) <= 1 {
		return ""
	}
	return strings.Join(path[1:], ".")
}

// ApplyConfig sets cmd's flags from its section of the config file loaded into
// v. A flag given on the command line keeps its value, as does a flag whose
// environment variable fallback is set, so the precedence is command line, then
// environment, then config file, then the flag's default. Keys are flag names
// without the leading dashes. A key that is not one of cmd's flags is an error,
// so a typo is not silently ignored.
func ApplyConfig(cmd *cobra.Command, v *viper.Viper) error {
	section := ConfigSection(cmd)
	if section == "" || !v.IsSet(section) {
		return nil
	}
	settings, ok := v.Get(section).(map[string]any)
	if !ok {
		return fmt.Errorf("config section %q must be a map of flag names to values", section)
	}

	keys := make([]string, 0, len(settings))
	for key := range settings {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	flags := cmd.Flags()
	var unknown []string
	for _, key := range keys {
		f := flags.Lookup(key)
		if f == nil || key == ConfigFlag {
			unknown = append(unknown, key)
			continue
		}
		if f.Changed || os.Getenv(envFallbacks[key]) != "" {
			continue
		}
		if err := setFlag(flags, f, settings[key]); err != nil {
			return fmt.Errorf("config %s.%s: %w", section, key, err)
		}
	}
	if len(unknown) > 0 {
		return fmt.Errorf("config section %q has unknown keys: %s", section, strings.Join(unknown, ", "))
	}
	return nil
}

// setFlag sets f from a decoded config value. A list sets a slice flag to
// exactly its elements; anything else is set from its string form, as if it
// had been given on the command line.
func setFlag(flags *pflag.FlagSet, f *pflag.Flag, value any) error {
	switch value := value.(type) {
	case map[string]any:
		return fmt.Errorf("must be a value, not a map")
	case []any:
		items := make([]string, len(value))
		for i, item := range value {
			if _, ok := item.(map[string]any); ok {
				return fmt.Errorf("list items must be values, not maps")
			}
			items[i] = fmt.Sprint(item)
		}
		slice, ok := f.Value.(pflag.SliceValue)
		if !ok {
			return fmt.Errorf("is a list, but --%s takes a single value", f.Name)
		}
		if err := slice.Replace(items); err != nil {
			return err
		}
		f.Changed = true
		return nil
	case nil:
		return fmt.Errorf("has no value")
	default:
		return flags.Set(f.Name, fmt.Sprint(value))
	}
}
