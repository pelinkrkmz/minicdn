// Command purge removes objects from the caches of all edges.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/pelinkrkmz/minicdn/internal/purge"
	"github.com/redis/go-redis/v9"
)

func main() {
	addr := flag.String("redis", "127.0.0.1:16379", "Redis address")
	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: purge [-redis addr] /path | '/prefix/*' | '*'")
	}
	flag.Parse()
	if flag.NArg() != 1 {
		flag.Usage()
		os.Exit(2)
	}
	if err := run(*addr, flag.Arg(0)); err != nil {
		fmt.Fprintln(os.Stderr, "purge:", err)
		os.Exit(1)
	}
	fmt.Println("purge sent to all edges")
}

func run(addr, target string) error {
	p, err := purge.Parse(target)
	if err != nil {
		return err
	}
	rdb := redis.NewClient(&redis.Options{Addr: addr})
	defer rdb.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return purge.Publish(ctx, rdb, p)
}
