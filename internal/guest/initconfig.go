package guest

import (
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"prison/internal/broker/protocol"
	"prison/internal/guest/procrun"
)

type initConfiguration struct {
	token         string
	brokerPort    int
	sudo          bool
	persistPaths  []string
	readOnlyFiles []string
	command       []string
}

func readInitConfiguration(arguments []string,
	lookupEnv func(string) (string, bool)) (initConfiguration, error) {
	configuration := initConfiguration{
		brokerPort: protocol.DefaultBrokerPort,
		command:    arguments,
	}
	if len(arguments) == 0 {
		return configuration, errors.New("init needs the command to run")
	}
	token, ok := lookupEnv("PRISON_TOKEN")
	if !ok || token == "" {
		return configuration, errors.New(
			"PRISON_TOKEN is not set. Start the box with `prison up`")
	}
	configuration.token = token
	if text, ok := lookupEnv("PRISON_BROKER_PORT"); ok && text != "" {
		port, err := strconv.Atoi(text)
		if err != nil || port < 1 || port > 65535 {
			return configuration, fmt.Errorf(
				"PRISON_BROKER_PORT=%q is not a port number", text)
		}
		configuration.brokerPort = port
	}
	if value, ok := lookupEnv("PRISON_SUDO"); ok {
		configuration.sudo = value == "yes"
	}
	persistPaths, _ := lookupEnv("PRISON_PERSIST_PATHS")
	configuration.persistPaths = pathList(persistPaths)
	readOnlyFiles, _ := lookupEnv("PRISON_READ_ONLY_FILES")
	configuration.readOnlyFiles = pathList(readOnlyFiles)
	return configuration, nil
}

func pathList(value string) []string {
	var paths []string
	for _, path := range strings.Split(value, ":") {
		if path != "" {
			paths = append(paths, path)
		}
	}
	return paths
}

func childEnvironment(environment []string, dev procrun.Identity) []string {
	dropped := map[string]bool{
		"PRISON_TOKEN": true,
		"HOME":         true,
		"USER":         true,
		"LOGNAME":      true,
	}
	result := make([]string, 0, len(environment)+3)
	for _, entry := range environment {
		name, _, _ := strings.Cut(entry, "=")
		if !dropped[name] {
			result = append(result, entry)
		}
	}
	return append(result, "HOME="+dev.Home, "USER="+procrun.DevUserName,
		"LOGNAME="+procrun.DevUserName)
}

// parentsUnderHome exists because the isolators create these directories as
// root.
func parentsUnderHome(home, path string) []string {
	var parents []string
	parent := filepath.Dir(path)
	for strings.HasPrefix(parent, home+"/") {
		parents = append(parents, parent)
		parent = filepath.Dir(parent)
	}
	return parents
}
