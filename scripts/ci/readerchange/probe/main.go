// Command probe prints how internal/mdcode reads the files named on its
// standard input, one root-relative slash path per line: for each, the path,
// the sha256 of mdcode.Mask over its body and the sha256 of the per-line
// FenceScanner.Code verdicts ('1' or '0'), tab-separated — the reading the
// committed-reading golden pins (internal/corpusreading).
//
// scripts/ci/readerchange builds this file in two trees, the pull request's
// and its base's, and feeds both the head's content: the two outputs differ
// exactly where the reader changed. It imports internal/mdcode alone, and only
// the calls the golden's reading makes, so the base's reader builds it too.
package main

import (
	"bufio"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/SocialGouv/iterion/internal/mdcode"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: probe <root> < paths")
		os.Exit(2)
	}
	root := os.Args[1]
	in := bufio.NewScanner(os.Stdin)
	out := bufio.NewWriter(os.Stdout)
	for in.Scan() {
		p := in.Text()
		if p == "" {
			continue
		}
		if strings.ContainsAny(p, "\t\r") {
			fmt.Fprintf(os.Stderr, "probe: %q cannot be printed: the output is tab-separated\n", p)
			os.Exit(1)
		}
		body, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(p)))
		if err != nil {
			fmt.Fprintf(os.Stderr, "probe: %v\n", err)
			os.Exit(1)
		}
		var f mdcode.FenceScanner
		var code []byte
		for _, line := range mdcode.Lines(string(body)) {
			if f.Code(line) {
				code = append(code, '1')
			} else {
				code = append(code, '0')
			}
		}
		fmt.Fprintf(out, "%s\t%x\t%x\n", p, sha256.Sum256([]byte(mdcode.Mask(string(body)))), sha256.Sum256(code))
	}
	if err := in.Err(); err != nil {
		fmt.Fprintf(os.Stderr, "probe: read the paths: %v\n", err)
		os.Exit(1)
	}
	if err := out.Flush(); err != nil {
		fmt.Fprintf(os.Stderr, "probe: %v\n", err)
		os.Exit(1)
	}
}
