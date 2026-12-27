package sign

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"prison/internal/broker/protocol"
	"prison/internal/guest/boxapi"
)

type sshSignOptions struct {
	printPublicKey bool
	mode           string
	namespace      string
	keyFile        string
	target         string
}

// parseSSHSignArguments parses the arguments that git passes to
// `gpg.ssh.program`.
func parseSSHSignArguments(arguments []string) (sshSignOptions, error) {
	options := sshSignOptions{namespace: "git"}
	if len(arguments) > 0 && arguments[0] == "--print-public-key" {
		if len(arguments) > 1 {
			return sshSignOptions{}, fmt.Errorf("unexpected argument %q",
				arguments[1])
		}
		options.printPublicKey = true
		return options, nil
	}
	afterDoubleDash := false
	for index := 0; index < len(arguments); index++ {
		argument := arguments[index]
		if !afterDoubleDash {
			if argument == "--" {
				afterDoubleDash = true
				continue
			}
			if len(argument) >= 2 && argument[0] == '-' {
				flagName := argument[:2]
				switch flagName {
				case "-Y", "-n", "-f", "-O", "-I", "-s", "-r", "-P":
					var value string
					if len(argument) > 2 {
						value = argument[2:]
					} else {
						if index+1 >= len(arguments) {
							return sshSignOptions{}, fmt.Errorf(
								"flag %s requires a value", flagName)
						}
						value = arguments[index+1]
						index++
					}
					switch flagName {
					case "-Y":
						options.mode = value
					case "-n":
						options.namespace = value
					case "-f":
						options.keyFile = value
					}
					continue
				}
				continue
			}
		}
		if options.target != "" {
			return sshSignOptions{}, fmt.Errorf("unexpected argument %q",
				argument)
		}
		if argument == "" {
			return sshSignOptions{}, errors.New("target file path is empty")
		}
		options.target = argument
	}
	return options, nil
}

func publicKeyPrefix(text string) string {
	fields := strings.Fields(strings.SplitN(text, "\n", 2)[0])
	if len(fields) < 2 {
		return strings.Join(fields, " ")
	}
	return fields[0] + " " + fields[1]
}

func chooseSigningKey(keys []protocol.KeyDescription,
	wanted string) (protocol.KeyDescription, bool) {
	var candidates []protocol.KeyDescription
	for _, key := range keys {
		publicKey := key.PublicKeyText()
		if publicKey == "" {
			continue
		}
		candidates = append(candidates, key)
		if wanted != "" && publicKeyPrefix(publicKey) == wanted {
			return key, true
		}
	}
	if len(candidates) == 1 {
		return candidates[0], true
	}
	return protocol.KeyDescription{}, false
}

// RunSSH replaces `ssh-keygen -Y sign`.
func RunSSH(arguments []string, client *boxapi.Client, stdin io.Reader,
	stdout, stderr io.Writer) int {
	options, err := parseSSHSignArguments(arguments)
	if err != nil {
		fmt.Fprintf(stderr, "prison-ssh-sign: %v\n", err)
		return 2
	}
	ctx := context.Background()
	if options.printPublicKey {
		keys, err := client.Keys(ctx)
		if err != nil {
			fmt.Fprintf(stderr, "prison-ssh-sign: %v\n", err)
			return 1
		}
		for _, key := range keys {
			if publicKey := key.PublicKeyText(); publicKey != "" {
				fmt.Fprint(stdout, withTrailingNewline(publicKey))
				return 0
			}
		}
		fmt.Fprintln(stderr, "prison-ssh-sign: this project has no SSH signing"+
			" key. Run `prison secret grant` on the host")
		return 1
	}
	if options.mode != "sign" {
		fmt.Fprintln(stderr, "prison-ssh-sign: only `-Y sign` is supported."+
			" Use ssh-keygen to verify")
		return 2
	}
	wanted := ""
	if options.keyFile != "" {
		content, err := os.ReadFile(options.keyFile)
		if err != nil {
			fmt.Fprintf(stderr, "prison-ssh-sign: %v\n", err)
			return 1
		}
		wanted = publicKeyPrefix(string(content))
	}
	keys, err := client.Keys(ctx)
	if err != nil {
		fmt.Fprintf(stderr, "prison-ssh-sign: %v\n", err)
		return 1
	}
	key, ok := chooseSigningKey(keys, wanted)
	if !ok {
		fmt.Fprintln(stderr, "prison-ssh-sign: no signing secret matches the"+
			" key. Run `prison secret grant` on the host")
		return 1
	}
	var payload []byte
	if options.target != "" {
		payload, err = os.ReadFile(options.target)
	} else {
		payload, err = io.ReadAll(stdin)
	}
	if err != nil {
		fmt.Fprintf(stderr, "prison-ssh-sign: %v\n", err)
		return 1
	}
	signature, err := client.Sign(ctx, key.Secret, payload, options.namespace)
	if err != nil {
		fmt.Fprintf(stderr, "prison-ssh-sign: %v\n", err)
		return 1
	}
	output := withTrailingNewline(signature)
	if options.target == "" {
		fmt.Fprint(stdout, output)
		return 0
	}
	if err := os.WriteFile(options.target+".sig", []byte(output),
		0o644); err != nil {
		fmt.Fprintf(stderr, "prison-ssh-sign: %v\n", err)
		return 1
	}
	return 0
}
