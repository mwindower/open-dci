// bmpstation is the lab's BMP station: the gateways' FRR reports its BGP
// routes to it (bmp targets in their frr.conf). It keeps the current state in
// memory and serves it as JSON over HTTP, for the e2e tests.
package main

import (
	"flag"
	"log/slog"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/mwindower/open-dci/lab/internal/bmp"
)

func main() {
	listen := flag.String("listen", ":5000", "BMP listen address")
	httpAddr := flag.String("http", ":5001", "HTTP listen address (state as JSON)")
	flag.Parse()
	st := &bmp.Station{Log: slog.Default()}
	l, err := net.Listen("tcp", *listen)
	if err != nil {
		slog.Error("listen", "err", err)
		os.Exit(1)
	}
	slog.Info("BMP station", "listen", *listen, "http", *httpAddr)
	srv := &http.Server{Addr: *httpAddr, Handler: st, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		slog.Error("http", "err", srv.ListenAndServe())
		os.Exit(1)
	}()
	slog.Error("accept", "err", st.Serve(l))
	os.Exit(1)
}
