package procrun

import (
	"math"
	"os"
	"strconv"
	"strings"
)

const (
	DevUserName   = "dev"
	fallbackDevID = 501
	passwdPath    = "/etc/passwd"
)

type Identity struct {
	Name string
	UID  int
	GID  int
	Home string
}

func fallbackDev() Identity {
	return Identity{
		Name: DevUserName,
		UID:  fallbackDevID,
		GID:  fallbackDevID,
		Home: "/home/dev",
	}
}

func parsePasswdLine(line string) (Identity, bool) {
	fields := strings.Split(line, ":")
	if len(fields) < 6 {
		return Identity{}, false
	}
	uid, uidErr := strconv.Atoi(fields[2])
	gid, gidErr := strconv.Atoi(fields[3])
	if uidErr != nil || gidErr != nil || uid < 0 || gid < 0 ||
		uint64(uid) > math.MaxUint32 || uint64(gid) > math.MaxUint32 {
		return Identity{}, false
	}
	return Identity{
		Name: fields[0],
		UID:  uid,
		GID:  gid,
		Home: fields[5],
	}, true
}

func parsePasswdByName(content, name string) (Identity, bool) {
	for _, line := range strings.Split(content, "\n") {
		identity, ok := parsePasswdLine(line)
		if ok && identity.Name == name {
			return identity, true
		}
	}
	return Identity{}, false
}

func parsePasswdByUID(content string, uid int) (Identity, bool) {
	if uid < 0 || uint64(uid) > math.MaxUint32 {
		return Identity{}, false
	}
	for _, line := range strings.Split(content, "\n") {
		identity, ok := parsePasswdLine(line)
		if ok && identity.UID == uid {
			return identity, true
		}
	}
	return Identity{}, false
}

func lookupByName(name string) (Identity, bool) {
	content, err := os.ReadFile(passwdPath)
	if err != nil {
		return Identity{}, false
	}
	return parsePasswdByName(string(content), name)
}

func LookupByUID(uid int) (Identity, bool) {
	content, err := os.ReadFile(passwdPath)
	if err != nil {
		return Identity{}, false
	}
	return parsePasswdByUID(string(content), uid)
}

func LookupDev() Identity {
	if identity, ok := lookupByName(DevUserName); ok {
		return identity
	}
	return fallbackDev()
}
