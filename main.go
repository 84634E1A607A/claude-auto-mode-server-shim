package main

import (
	"flag"
	"log"
	"net/http"
	"net/url"
	"os"
	"time"
)

func baseURL(value string) *url.URL {
	u, err := url.Parse(value)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" ||
		u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		log.Fatal("expected an HTTP(S) base URL without credentials, query or fragment")
	}
	return u
}

func main() {
	listen := flag.String("listen", "127.0.0.1:8080", "HTTP listen address")
	upstream := flag.String("upstream", "", "required Anthropic base URL (without /v1/messages)")
	classifier := flag.String("classifier-url", "", "classifier base URL (default: upstream)")
	model := flag.String("classifier-model", "", "classifier model (default: requested model)")
	timeout := flag.Duration("classifier-timeout", 30*time.Second, "total review deadline per response")
	file := flag.String("classifier-prompt", "", "system prompt file or directory with system.txt, screen.txt and review.txt")
	flag.Parse()
	if *upstream == "" || *timeout <= 0 || flag.NArg() != 0 {
		flag.Usage()
		os.Exit(2)
	}
	prompts, err := loadPrompts(*file)
	if err != nil {
		log.Fatal(err)
	}
	p := proxy{upstream: baseURL(*upstream), model: *model, timeout: *timeout,
		key: os.Getenv("CLASSIFIER_API_KEY"), prompts: prompts}
	p.classifier = p.upstream
	if *classifier != "" {
		p.classifier = baseURL(*classifier)
	}
	server := &http.Server{Addr: *listen, Handler: &p, ReadHeaderTimeout: 10 * time.Second}
	log.Printf("listening on %s, upstream %s, classifier %s", *listen, p.upstream, p.classifier)
	log.Fatal(server.ListenAndServe())
}
