package skift_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"

	"connectrpc.com/connect"
	connectv2 "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/steading-ai/skift/gen/skift/v1/skiftv1connect"

	"github.com/steading-ai/mill/internal/skift"
)

// A skift on another host is reached over an http(s) address, and mill sends
// it nothing to say who is asking: skift knows a remote caller by its
// tailnet node.
var _ = Describe("Dialling skift by address", Label("unit"), func() {
	It("sends the call to the address, with no credential", func() {
		var mu sync.Mutex
		var path string
		var header http.Header
		mux := http.NewServeMux()
		skiftMux := http.NewServeMux()
		served := connectv2.NewServer()
		skiftv1connect.RegisterGraphServiceHandler(served, skiftv1connect.UnimplementedGraphServiceHandler{})
		connecthttp.Mount(skiftMux, served)
		mux.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			path, header = r.URL.Path, r.Header.Clone()
			mu.Unlock()
			skiftMux.ServeHTTP(w, r)
		}))
		server := httptest.NewServer(mux)
		DeferCleanup(server.Close)

		// A trailing slash is the operator's habit, not a second path.
		client, err := skift.DialAddress(server.URL+"/", "mill")
		Expect(err).NotTo(HaveOccurred())
		_, err = client.GetProject(context.Background())

		Expect(connect.CodeOf(err)).To(Equal(connect.CodeUnimplemented), "the handler at the address answered")
		mu.Lock()
		defer mu.Unlock()
		Expect(path).To(Equal("/skift.v1.GraphService/GetProject"))
		Expect(header).NotTo(HaveKey("Authorization"))
		Expect(header).NotTo(HaveKey("Cookie"))
	})

	DescribeTable("refuses an address that is not an http or https URL, before any call",
		func(address string) {
			_, err := skift.DialAddress(address, "mill")
			Expect(err).To(MatchError(ContainSubstring("http or https")))
		},
		Entry("a bare host", "skift.example.ts.net"),
		Entry("a socket path", "/run/skift/skift.sock"),
		Entry("another scheme", "ftp://skift.example.ts.net"),
		Entry("no host", "http://"),
	)

	DescribeTable("refuses an address carrying more than where skift is, and repeats no secret",
		func(address string) {
			_, err := skift.DialAddress(address, "mill")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).NotTo(ContainSubstring("hunter2"))
		},
		Entry("a username and password", "http://operator:hunter2@skift.example.ts.net"),
		Entry("a username alone", "http://hunter2@skift.example.ts.net"),
		Entry("a password in an address that does not parse", "http://operator:hunter2/x@skift.example.ts.net"),
		Entry("a password under another scheme", "ftp://operator:hunter2@skift.example.ts.net"),
		Entry("a password with no scheme", "operator:hunter2@skift.example.ts.net"),
		Entry("a password where the port goes", "http://operator:hunter2"),
		Entry("a password before an escaped @", "http://operator:hunter2%40skift.example.ts.net:7002"),
		Entry("a password and nothing else of a URL", "operator:hunter2"),
		Entry("a password after a leading space", " http://operator:hunter2"),
		Entry("a path, which mill would print", "http://skift.example.ts.net/hunter2"),
		Entry("a query", "http://skift.example.ts.net?token=hunter2"),
		Entry("an empty query", "http://skift.example.ts.net/?"),
		Entry("a fragment", "http://skift.example.ts.net#hunter2"),
	)
})
