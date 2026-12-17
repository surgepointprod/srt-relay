package srt

import "testing"

func TestNormalizePacketFilter(t *testing.T) {
	cases := map[string]string{
		"": "",
		"fec,arq:always,cols:8,layout:staircase,rows:4": "fec,cols:8,rows:4,layout:staircase,arq:always",
		"fec,cols:8,rows:4,layout:staircase,arq:always": "fec,cols:8,rows:4,layout:staircase,arq:always",
		"fec,cols:10,rows:-5":                           "fec,cols:10,rows:-5",
	}
	for in, want := range cases {
		if got := NormalizePacketFilter(in); got != want {
			t.Errorf("NormalizePacketFilter(%q) = %q, want %q", in, got, want)
		}
	}
}
