package main

import (
	"fmt"
	"os"
	"strings"
)

var version string

func main() {
	if len(os.Args) > 1 && os.Args[1] == "help" {
		topic := strings.Join(os.Args[2:], " ")
		extra := "legacy"
		if version == "1.0.2" {
			extra = "comment"
		}
		tree := map[string][]string{"": {"video", extra}, "video": {"list"}, "video list": nil, extra: {"list"}, extra + " list": nil}
		children, ok := tree[topic]
		if !ok {
			os.Exit(1)
		}
		usage := strings.TrimSpace("douyin-open-cli " + topic)
		fmt.Printf("Usage:\n  %s [flags]\n", usage)
		if len(children) > 0 {
			fmt.Println("\nAvailable Commands:")
			for _, child := range children {
				fmt.Println("  " + child + "   fixture command")
			}
		}
		return
	}
	switch strings.Join(os.Args[1:], " ") {
	case "self update --check":
		fmt.Printf(`{"ok":true,"data":{"current_version":%q,"latest_version":"1.0.2","update_available":%t}}`, version, version != "1.0.2")
	case "--version":
		fmt.Println("douyin-open-cli version", version)
	default:
		os.Exit(1)
	}
}
