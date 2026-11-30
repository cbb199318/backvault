// bridgecheck 是开发期用的自检程序：起一个 restic REST 桥，
// 底层落到本地目录，然后你可以用真正的 restic 去打它，验证协议实现。
//
//	go run ./cmd/bridgecheck -root /tmp/fakepan -sock /tmp/bv.sock
//	restic -r rest:http+unix:///tmp/bv.sock:/demo/ -p pass.txt init
//
// 换成网盘 driver 后，同样这段用来回归测试——协议层不该因为换了底层而变。
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"

	"encbackup-server/cloudsvc"
)

func main() {
	root := flag.String("root", "", "把哪个本地目录当作「网盘」根（必填）")
	sock := flag.String("sock", "/tmp/backvault-bridge.sock", "unix socket 路径")
	debug := flag.Bool("debug", true, "打印每个请求")
	flag.Parse()

	if *root == "" {
		log.Fatal("必须给 -root")
	}
	if err := os.MkdirAll(*root, 0o755); err != nil {
		log.Fatal(err)
	}
	drv, err := cloudsvc.NewLocalFS(*root)
	if err != nil {
		log.Fatal(err)
	}

	srv := &cloudsvc.Server{
		Drivers: func(repoID string) (cloudsvc.Driver, error) {
			// 单仓库模式：任何 repoID 都映射到同一个目录
			return drv, nil
		},
		Concurrency: 5,
		Debug:       *debug,
	}

	_ = os.Remove(*sock)
	ln, err := net.Listen("unix", *sock)
	if err != nil {
		log.Fatal(err)
	}
	if err := os.Chmod(*sock, 0o600); err != nil {
		log.Printf("chmod socket 失败: %v", err)
	}
	defer os.Remove(*sock)

	log.Printf("桥已就绪：%s → %s", *sock, *root)
	log.Printf("restic -r rest:http+unix://%s:/demo/ ...", *sock)

	hs := &http.Server{Handler: srv.Handler()}

	go func() {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
		<-sig
		log.Println("关闭中…")
		_ = hs.Shutdown(context.Background())
	}()

	if err := hs.Serve(ln); err != nil && err != http.ErrServerClosed {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
