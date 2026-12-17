package main

import (
	"bytes"
	"net/netip"
	"reflect"
	"testing"
)

func TestWakePacketAndDirectlyConnectedScope(t *testing.T) {
	packet, err := magicPacket("00:11:22:33:44:55")
	if err != nil {
		t.Fatal(err)
	}
	if len(packet) != 102 || !bytes.Equal(packet[:6], bytes.Repeat([]byte{255}, 6)) || !bytes.Equal(packet[6:], bytes.Repeat([]byte{0, 17, 34, 51, 68, 85}, 16)) {
		t.Fatal("incorrect wake packet")
	}
	for _, mac := range []string{"00:00:00:00:00:00", "ff:ff:ff:ff:ff:ff", "00:11:22", "01:11:22:33:44:55"} {
		if _, err := magicPacket(mac); err == nil {
			t.Fatal("invalid MAC", mac)
		}
	}
	prefixes := []netip.Prefix{netip.MustParsePrefix("10.0.0.10/16"), netip.MustParsePrefix("10.0.0.20/24")}
	local, dest, err := wakeDestination(netip.MustParseAddr("10.0.0.42"), prefixes)
	if err != nil || local.String() != "10.0.0.20" || dest.String() != "10.0.0.255" {
		t.Fatal(local, dest, err)
	}
	if _, _, err := wakeDestination(netip.MustParseAddr("10.1.0.1"), prefixes); err == nil {
		t.Fatal("off-link wake accepted")
	}
	if _, _, err := wakeDestination(netip.MustParseAddr("10.0.0.1"), []netip.Prefix{netip.MustParsePrefix("10.0.0.0/31")}); err == nil {
		t.Fatal("point-to-point broadcast accepted")
	}
}

func TestLinuxActionCommands(t *testing.T) {
	all := func(string) bool { return true }
	none := func(string) bool { return false }
	only := func(paths ...string) func(string) bool {
		return func(p string) bool {
			for _, q := range paths {
				if p == q {
					return true
				}
			}
			return false
		}
	}
	cases := []struct {
		action string
		exists func(string) bool
		want   []string
		inter  bool
	}{
		{"ping", all, []string{"/usr/bin/ping", "-n", "-c", "4", "-W", "1", "10.0.0.7"}, false},
		{"traceroute", all, []string{"/usr/bin/tracepath", "-n", "-m", "16", "10.0.0.7"}, false},
		{"traceroute", only("/usr/sbin/traceroute"), []string{"/usr/sbin/traceroute", "-n", "-m", "16", "-w", "1", "-q", "1", "10.0.0.7"}, false},
		{"ssh", all, []string{"/usr/bin/x-terminal-emulator", "-e", "/usr/bin/ssh", "-p", "22", "10.0.0.7"}, true},
		{"rdp", all, []string{"/usr/bin/xfreerdp3", "/v:10.0.0.7"}, true},
		{"rdp", only("/usr/bin/remmina"), []string{"/usr/bin/remmina", "-c", "rdp://10.0.0.7"}, true},
	}
	for _, c := range cases {
		program, args, inter, err := linuxActionCommand(c.action, "10.0.0.7", c.exists)
		if err != nil || !reflect.DeepEqual(append([]string{program}, args...), c.want) || inter != c.inter {
			t.Fatalf("%s: %q %q %v %v", c.action, program, args, inter, err)
		}
	}
	for _, action := range []string{"ping", "traceroute", "ssh", "rdp"} {
		if _, _, _, err := linuxActionCommand(action, "10.0.0.7", none); err == nil {
			t.Fatalf("%s without a program succeeded", action)
		}
	}
	if _, _, _, err := linuxActionCommand("ssh", "10.0.0.7", only("/usr/bin/ssh")); err == nil {
		t.Fatal("ssh without a terminal succeeded")
	}
	for _, ip := range []string{"10.0.0.7 -oProxyCommand=id", "-oProxyCommand=id", "host.lan", "fe80::1", "010.0.0.7"} {
		if _, _, _, err := linuxActionCommand("ssh", ip, all); err == nil {
			t.Fatalf("address %q accepted", ip)
		}
	}
	if _, _, _, err := linuxActionCommand("shell", "10.0.0.7", all); err == nil {
		t.Fatal("unknown action accepted")
	}
}
