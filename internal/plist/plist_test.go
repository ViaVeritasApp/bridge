package plist

import (
	"bytes"
	"testing"
	"time"
)

func TestDecode(t *testing.T) {
	v, err := Decode([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>name</key><string> Homelab </string>
	<key>result</key><integer>1</integer>
	<key>allowed</key><integer>-2147409654</integer>
	<key>policy</key>
	<data>
	KoZIhvdjZAED
	</data>
	<key>when</key><date>2025-12-16T18:52:27Z</date>
	<key>on</key><true/>
	<key>list</key><array><string>a</string><dict/></array>
</dict>
</plist>`))
	if err != nil {
		t.Fatal(err)
	}
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("%T", v)
	}
	if m["name"] != "Homelab" || m["result"] != int64(1) || m["allowed"] != int64(-2147409654) || m["on"] != true {
		t.Errorf("%v", m)
	}
	if b, _ := m["policy"].([]byte); !bytes.Equal(b, []byte{0x2a, 0x86, 0x48, 0x86, 0xf7, 0x63, 0x64, 0x01, 0x03}) {
		t.Errorf("data %x", b)
	}
	if w, _ := m["when"].(time.Time); !w.Equal(time.Date(2025, 12, 16, 18, 52, 27, 0, time.UTC)) {
		t.Errorf("date %v", m["when"])
	}
	if l, _ := m["list"].([]any); len(l) != 2 || l[0] != "a" {
		t.Errorf("list %v", m["list"])
	}
	if _, err := Decode([]byte("<plist><dict><key>x</key>")); err == nil {
		t.Error("a cut plist was read")
	}
}
