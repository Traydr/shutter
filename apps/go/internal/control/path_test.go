package control

import "testing"

// Every expectation in this file was observed from the Node service's stack
// (Hono 4.13 on @hono/node-server 2.1) by sending it the same request line.

func TestResolveTargetMatchesTheNodeService(t *testing.T) {
	cases := []struct {
		target   string
		pathname string
		routed   string
	}{
		{"/healthz", "/healthz", "/healthz"},
		{"/healthz?a=b", "/healthz", "/healthz"},
		{"/healthz#frag", "/healthz", "/healthz"},
		{"/healthz?a=%zz", "/healthz", "/healthz"},
		{"/healthz?a=\\", "/healthz", "/healthz"},
		{"http://other.example/healthz", "/healthz", "/healthz"},
		{"https://other.example", "/", "/"},
		{"http://other.example?x=1", "/", "/"},
		{"/%68ealthz", "/%68ealthz", "/healthz"},
		{"//healthz", "//healthz", "//healthz"},
		// Dot segments are resolved before routing, encoded or not.
		{"/v1/spaces/./sources", "/v1/spaces/sources", "/v1/spaces/sources"},
		{"/v1/spaces/a/../a/sources", "/v1/spaces/a/sources", "/v1/spaces/a/sources"},
		{"/v1/spaces/%2e/sources", "/v1/spaces/sources", "/v1/spaces/sources"},
		{"/v1/spaces/%2E%2e/sources", "/v1/sources", "/v1/sources"},
		{"/v1/admin/../healthz", "/v1/healthz", "/v1/healthz"},
		{"/a/..", "/", "/"},
		{"/a/.", "/a/", "/a/"},
		{"/a/b/..", "/a/", "/a/"},
		{"/p/%2e", "/p/", "/p/"},
		{"/p/%2e%2e%2Fq", "/p/%2e%2e%2Fq", "/p/..%2Fq"},
		{"/p/%252e%252e", "/p/%252e%252e", "/p/%252e%252e"},
		{"/p/a%00b%0A", "/p/a%00b%0A", "/p/a\x00b\n"},
		{"/p/%7e%41%5c", "/p/%7e%41%5c", "/p/~A\\"},
		{"/p/x%23y%3Fz", "/p/x%23y%3Fz", "/p/x%23y%3Fz"},
		{"/p/%E2%80%A8", "/p/%E2%80%A8", "/p/\u2028"},
		{"/p/%F4%90%80%80", "/p/%F4%90%80%80", "/p/%F4%90%80%80"},
		{"/p/%C3%28", "/p/%C3%28", "/p/%C3%28"},
		{"/p/%e9", "/p/%e9", "/p/%e9"},
		{"/v1/spaces/.../sources", "/v1/spaces/.../sources", "/v1/spaces/.../sources"},
		// An encoded slash stays inside its segment; other escapes are decoded for matching.
		{"/sources/a%2Fb%2fc/x", "/sources/a%2Fb%2fc/x", "/sources/a%2Fb%2fc/x"},
		{"/vid%65o/s%20p", "/vid%65o/s%20p", "/video/s p"},
		{"/a%252Fb", "/a%252Fb", "/a%252Fb"},
		{"/%C3%A9%e2%82%ac", "/%C3%A9%e2%82%ac", "/é€"},
		// Escapes that are not UTF-8 stay as written; the rest of the path still decodes.
		{"/a%ffb%2Fc/%41", "/a%ffb%2Fc/%41", "/a%ffb%2Fc/A"},
		{"/%C0%AF%E0%80%AF", "/%C0%AF%E0%80%AF", "/%C0%AF%E0%80%AF"},
		{"/%ED%A0%80x%F0%9F%98%80", "/%ED%A0%80x%F0%9F%98%80", "/%ED%A0%80x😀"},
		// Characters a path may not hold are percent-encoded, then decoded for matching.
		{"/a\"<>^`{|}b", "/a%22%3C%3E%5E%60%7B|%7Db", "/a\"<>^`{|}b"},
		{"/sp;x=1/a+b", "/sp;x=1/a+b", "/sp;x=1/a+b"},
		{"/%3F%23%3B%40%26%3D%2B%24%2C", "/%3F%23%3B%40%26%3D%2B%24%2C", "/%3F%23%3B%40%26%3D%2B%24%2C"},
	}

	for _, vector := range cases {
		resolved, ok := resolveTarget(vector.target)
		if !ok {
			t.Errorf("%q was refused", vector.target)

			continue
		}
		if resolved.pathname != vector.pathname || resolved.routed != vector.routed {
			t.Errorf("%q resolved to pathname %q, routed %q; want %q, %q",
				vector.target, resolved.pathname, resolved.routed, vector.pathname, vector.routed)
		}
	}
}

func TestResolveTargetRefusesWhatTheNodeServiceAnswered400(t *testing.T) {
	for _, target := range []string{
		"*",
		"",
		"healthz",
		"/v1/spaces/sp\\x/sources",
		"http://other.example\\healthz",
		"/caf\xe9",
		"/a b",
		"/a\x00b",
	} {
		if _, ok := resolveTarget(target); ok {
			t.Errorf("%q was accepted", target)
		}
	}
}

// The Node service matched a malformed escape literally. net/http answers 400
// to such a request line before any handler runs, so the router agrees with
// the server it runs under.
func TestResolveTargetRefusesMalformedEscapes(t *testing.T) {
	for _, target := range []string{"/a%zzb", "/a%2", "/a%", "/%%34%31"} {
		if _, ok := resolveTarget(target); ok {
			t.Errorf("%q was accepted", target)
		}
	}
}

func TestDecodeParameterMatchesTheNodeService(t *testing.T) {
	cases := [][2]string{
		{"src", "src"},
		{"a%2Fb%2fc", "a/b/c"},
		{"a%252Fb", "a%2Fb"},
		{"a+b", "a+b"},
		{"%22%3C%7B%7C%5E%60%5C%3F%23%3B%40%26%3D%2B%24%2C", "\"<{|^`\\?#;@&=+$,"},
		{"a%00b%0A", "a\x00b\n"},
		{"a%ffb%2Fc", "a%ffb/c"},
		{"%C0%AF%E0%80%AF", "%C0%AF%E0%80%AF"},
		{"%ED%A0%80x😀", "%ED%A0%80x😀"},
		{"%F4%90%80%80", "%F4%90%80%80"},
		{"%C3", "%C3"},
		{"%C3%28", "%C3%28"},
		{"%e9", "%e9"},
		{"%2e%2e", ".."},
		{"..%2Fq", "../q"},
		{"%2F", "/"},
		{"x%23y%3Fz", "x#y?z"},
	}

	for _, vector := range cases {
		if decoded := decodeParameter(vector[0]); decoded != vector[1] {
			t.Errorf("decodeParameter(%q) = %q, want %q", vector[0], decoded, vector[1])
		}
	}
}
