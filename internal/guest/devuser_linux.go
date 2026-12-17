//go:build linux

package guest

import "os"

var fallbackDevIdentity = devIdentity{
	uid:  fallbackDevID,
	gid:  fallbackDevID,
	home: "/home/dev",
}

func lookupDevIdentity() devIdentity {
	content, err := os.ReadFile("/etc/passwd")
	if err != nil {
		return fallbackDevIdentity
	}
	if identity, ok := parsePasswdEntry(string(content), devUserName); ok {
		return identity
	}
	return fallbackDevIdentity
}
