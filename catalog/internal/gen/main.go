// gen 从 models.dev 和 LiteLLM 拉取最新数据，叠上补充表，写出 catalog/snapshot.json。
//
//	cd catalog && go generate          # 等价于 go run ./internal/gen -o snapshot.json
//
// -modelsdev / -litellm 可指向本地文件，离线重放某次下载（排查合并问题用）。
package main

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"sort"
	"time"

	"github.com/w23x0/Vox/catalog"
)

func main() {
	out := flag.String("o", "snapshot.json", "输出文件")
	mdFile := flag.String("modelsdev", "", "用本地 models.dev api.json 代替联网下载")
	llFile := flag.String("litellm", "", "用本地 LiteLLM 价格表代替联网下载")
	flag.Parse()

	var (
		c   *catalog.Catalog
		st  catalog.Stats
		err error
	)
	if *mdFile != "" || *llFile != "" {
		if *mdFile == "" || *llFile == "" {
			log.Fatal("-modelsdev 和 -litellm 要一起给")
		}
		md, err1 := os.ReadFile(*mdFile)
		ll, err2 := os.ReadFile(*llFile)
		if err1 != nil || err2 != nil {
			log.Fatal(err1, err2)
		}
		c, st, err = catalog.Merge(md, ll, time.Now())
		if err == nil {
			c.Sources = []catalog.SourceInfo{{Name: "models.dev", URL: *mdFile}, {Name: "litellm", URL: *llFile}, {Name: "vox", URL: "supplement.go"}}
		}
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		c, st, err = catalog.Build(ctx, catalog.Options{Client: &http.Client{Timeout: 90 * time.Second}})
	}
	if err != nil {
		log.Fatal(err)
	}

	var buf bytes.Buffer
	if err := c.Encode(&buf); err != nil {
		log.Fatal(err)
	}
	// 写出前先读回一遍，保证快照能被 Load 解析。
	if _, err := catalog.Load(bytes.NewReader(buf.Bytes())); err != nil {
		log.Fatal(err)
	}
	if err := os.WriteFile(*out, buf.Bytes(), 0o644); err != nil {
		log.Fatal(err)
	}

	fmt.Printf("wrote %s: %d bytes, %d providers, %d models\n", *out, buf.Len(), len(c.Providers), len(c.Models))
	fmt.Printf("models.dev %d, litellm matched %d / added %d / skipped %d, supplement merged %d / added %d\n",
		st.ModelsDev, st.LiteLLMMatched, st.LiteLLMAdded, st.LiteLLMSkipped, st.SupplementMerged, st.SupplementAdded)
	ids := make([]string, 0, len(st.PerProvider))
	for id := range st.PerProvider {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		fmt.Printf("  %-14s %d\n", id, st.PerProvider[id])
	}
}
