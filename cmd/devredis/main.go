// Command devredis runs an in-memory Redis substitute for local demos, so that
// trying the project does not require installing Redis. Not for production.
package main

import (
	"flag"
	"log/slog"
	"os"

	"github.com/alicebob/miniredis/v2"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:16379", "listen address")
	flag.Parse()
	if err := miniredis.NewMiniRedis().StartAddr(*addr); err != nil {
		slog.Error("devredis", "err", err)
		os.Exit(1)
	}
	slog.Info("devredis listening", "addr", *addr)
	select {}
}
