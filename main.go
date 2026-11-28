package main

import (
	_ "embed"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
)

//go:embed static/index.html
var indexHTML []byte

var cache = map[string]*ScenarioResult{}

func getScenario(name string) *ScenarioResult {
	if r, ok := cache[name]; ok {
		return r
	}
	r := RunScenario(name)
	if r != nil {
		cache[name] = r
	}
	return r
}

func main() {
	serve := flag.String("serve", "", "启动 Web 界面,例如 -serve :8080")
	scen := flag.String("scenario", "", "只跑一个场景 (s1|s2|s3|s4)")
	flag.Parse()

	if *serve != "" {
		http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Write(indexHTML)
		})
		http.HandleFunc("/api/scenarios", func(w http.ResponseWriter, r *http.Request) {
			list := []map[string]string{}
			for _, n := range []string{"s1", "s2", "s3", "s4"} {
				s := getScenario(n)
				list = append(list, map[string]string{"name": s.Name, "title": s.Title})
			}
			json.NewEncoder(w).Encode(list)
		})
		http.HandleFunc("/api/run", func(w http.ResponseWriter, r *http.Request) {
			s := getScenario(r.URL.Query().Get("s"))
			if s == nil {
				http.Error(w, "unknown scenario", 404)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(s)
		})
		fmt.Println("Web 界面: http://localhost" + *serve)
		log.Fatal(http.ListenAndServe(*serve, nil))
		return
	}

	names := []string{"s1", "s2", "s3", "s4"}
	if *scen != "" {
		names = []string{*scen}
	}
	for _, n := range names {
		fmt.Println(getScenario(n).TextSummary())
	}
}
