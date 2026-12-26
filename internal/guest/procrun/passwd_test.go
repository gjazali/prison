package procrun

import "testing"

func TestParsePasswdByNameAndUID(t *testing.T) {
	passwd := "root:x:0:0:root:/root:/bin/bash\n" +
		"dev:x:1000:1001::/home/dev:/bin/bash\n"
	wantDev := Identity{
		Name: "dev",
		UID:  1000,
		GID:  1001,
		Home: "/home/dev",
	}

	got, ok := parsePasswdByName(passwd, "dev")
	if !ok || got != wantDev {
		t.Fatalf("parsePasswdByName(dev) = %+v, %v, want %+v, true",
			got, ok, wantDev)
	}
	got, ok = parsePasswdByUID(passwd, 1000)
	if !ok || got != wantDev {
		t.Fatalf("parsePasswdByUID(1000) = %+v, %v, want %+v, true",
			got, ok, wantDev)
	}
	if _, ok := parsePasswdByName(passwd, "nobody"); ok {
		t.Fatal("parsePasswdByName(nobody) = found, want not found")
	}
	if _, ok := parsePasswdByUID(passwd, 9999); ok {
		t.Fatal("parsePasswdByUID(9999) = found, want not found")
	}
	if _, ok := parsePasswdByUID(passwd, -1); ok {
		t.Fatal("parsePasswdByUID(-1) = found, want not found")
	}
	if _, ok := parsePasswdByName("dev:x:abc:501::/home/dev:/bin/sh\n",
		"dev"); ok {
		t.Fatal("parsePasswdByName(bad uid) = found, want not found")
	}
	for _, line := range []string{
		"dev:x:-1:1000::/home/dev:/bin/sh\n",
		"dev:x:1000:-1::/home/dev:/bin/sh\n",
		"dev:x:4294967296:1000::/home/dev:/bin/sh\n",
		"dev:x:1000:4294967296::/home/dev:/bin/sh\n",
	} {
		if _, ok := parsePasswdByName(line, "dev"); ok {
			t.Fatalf("parsePasswdByName(%q) = found, want not found", line)
		}
	}
}
