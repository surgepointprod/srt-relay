package control

import "testing"

func TestParseStreamID(t *testing.T) {
	cases := []struct{ in, name, mode, user string }{
		{"#!::r=cam-a,m=publish", "cam-a", "publish", ""},
		{"#!::m=request,r=cam-b,u=trailer-d300", "cam-b", "request", "trailer-d300"},
		{"cam-c", "cam-c", "request", ""},
		{"", "", "request", ""},
	}
	for _, c := range cases {
		n, m, u := ParseStreamID(c.in)
		if n != c.name || m != c.mode || u != c.user {
			t.Errorf("%q -> %q %q %q", c.in, n, m, u)
		}
	}
	if StreamID("x", "publish", "edge1") != "#!::r=x,m=publish,u=edge1" {
		t.Fatal(StreamID("x", "publish", "edge1"))
	}
}
