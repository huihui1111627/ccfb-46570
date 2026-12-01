package main

import (
	"flag"
	"fmt"
	"os"

	"powermgr/selftest"
)

func main() {
	addr := flag.String("addr", ":8080", "serve 监听地址")
	flag.Parse()
	args := flag.Args()
	if len(args) < 1 {
		usage()
	}
	switch args[0] {
	case "selftest":
		rep := selftest.Run()
		fmt.Println(rep.String())
		if !rep.OK {
			os.Exit(1)
		}
	case "serve":
		runServer(*addr)
	case "-h", "--help", "help":
		usage()
	default:
		usage()
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "用法: powermgr [serve|selftest]")
	fmt.Fprintln(os.Stderr, "  serve     启动模拟服务与网页 (默认 :8080)")
	fmt.Fprintln(os.Stderr, "  selftest  固定种子全场景自测")
	os.Exit(2)
}
