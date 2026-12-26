package cli

import (
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"prison/internal/broker/brokerlog"
	"prison/internal/broker/control"
	"prison/internal/isolator"
	"prison/internal/ui"
	"prison/internal/vault"
)

const logTimeLayout = "2006-01-02T15:04:05"

func formatBrokerVersion(brokerVersion, cliVersion string) string {
	if brokerVersion == cliVersion {
		return brokerVersion
	}
	return fmt.Sprintf("%s (CLI is %s; run `prison broker restart`)",
		brokerVersion, cliVersion)
}

func describeBrokerInmateCredentials(
	credentials []control.InmateCredential,
) string {
	parts := make([]string, 0, len(credentials))
	for _, credential := range credentials {
		label := credential.Inmate
		if credential.Profile != "" &&
			credential.Profile != vault.DefaultInmateProfile {
			label += "/" + credential.Profile
		}
		parts = append(parts, fmt.Sprintf("%s (%s)", label, credential.Variable))
	}
	return strings.Join(parts, ", ")
}

func describeVaultState(state string) string {
	switch state {
	case control.VaultAbsent:
		return "absent. Run `prison secret init`"
	case control.VaultLocked:
		return "locked. Run `prison secret unlock`"
	case control.VaultUnlocked:
		return "unlocked"
	default:
		return state
	}
}

func describeListener(listener control.Listener) string {
	address := listener.Address
	if listener.Port != 0 {
		address = address + ":" + strconv.Itoa(listener.Port)
	}
	if listener.Bound {
		return address + ", bound"
	}
	if listener.Error != "" {
		return address + ", not bound: " + listener.Error
	}
	return address + ", not bound"
}

func shortProjectID(projectID string) string {
	if projectID == "" {
		return "-"
	}
	return projectID
}

func formatLogTime(moment time.Time) string {
	if moment.IsZero() {
		return ""
	}
	return moment.Format(logTimeLayout)
}

func describeBrokerLogEntry(entry brokerlog.Entry) string {
	switch {
	case entry.Path != "" && entry.Method != "":
		return entry.Method + " " + entry.Path
	case entry.Host != "" && entry.Port != 0:
		method := entry.Method
		if method == "" {
			method = "CONNECT"
		}
		target := net.JoinHostPort(entry.Host, strconv.Itoa(entry.Port))
		if entry.Protocol == "udp" {
			return fmt.Sprintf("%s %s/udp", method, target)
		}
		return fmt.Sprintf("%s %s", method, target)
	case entry.Host != "":
		return entry.Host
	case entry.Secret != "":
		return entry.Secret
	default:
		return entry.Outcome
	}
}

func describeBrokerLogStatus(entry brokerlog.Entry) string {
	if entry.Status == 0 {
		return entry.Outcome
	}
	if entry.Outcome == "" {
		return strconv.Itoa(entry.Status)
	}
	return fmt.Sprintf("%d %s", entry.Status, entry.Outcome)
}

func printPortLine(console *ui.Console, mapping isolator.PortMapping) {
	if mapping.Host == mapping.Guest {
		console.Summary("ports", "http://127.0.0.1:%d", mapping.Host)
		return
	}
	console.Summary("ports", "http://127.0.0.1:%d -> %d",
		mapping.Host, mapping.Guest)
}
