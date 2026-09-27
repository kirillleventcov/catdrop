// Command catdropwasmbuild builds catdrop's browser client and the static files a
// server needs to serve it.
//
// It mirrors tailcat's own wasm build: link only the tailscale.com features
// the data plane actually needs, strip the binary, and write precompressed
// variants alongside it. The compression is not optional polish. The wasm
// binary is tens of megabytes and every first page load pays for it, so a
// server that cannot negotiate Content-Encoding is serving several times more
// bytes than it needs to.
package main

import (
	"compress/gzip"
	"flag"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/klauspost/compress/zstd"
	"tailscale.com/feature/featuretags"
)

// keep is the set of tailscale.com features the build needs linked. Every
// other omittable feature is excluded via its ts_omit_ build tag.
//
// catdrop uses the data plane only, so it needs very little: netstack for
// userspace TCP, because wasm has no kernel TUN.
var keep = []featuretags.FeatureTag{"netstack"}

func main() {
	out := flag.String("out", "web/public", "directory to write the built files into")
	pkg := flag.String("pkg", "./wasm", "package to build for js/wasm")
	printTags := flag.Bool("print-tags", false, "print the computed build tags and exit")
	flag.Parse()

	if *printTags {
		fmt.Println(tags())
		return
	}
	if err := build(*pkg, *out); err != nil {
		log.Fatalf("catdropwasmbuild: %v", err)
	}
}

// tags returns the comma-joined -tags value, sorted so the same source tree
// always produces the same bytes.
func tags() string {
	keepSet := map[featuretags.FeatureTag]bool{}
	for _, ft := range keep {
		for dep := range featuretags.Requires(ft) {
			keepSet[dep] = true
		}
	}
	out := []string{"osusergo", "netgo", "omitidna", "omitpemdecrypt"}
	for ft := range featuretags.Features {
		if ft == "" || !ft.IsOmittable() || keepSet[ft] {
			continue
		}
		out = append(out, ft.OmitTag())
	}
	slices.Sort(out)
	return strings.Join(out, ",")
}

func build(pkg, outDir string) error {
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return err
	}
	wasmPath := filepath.Join(outDir, "main.wasm")

	cmd := exec.Command("go", "build", "-tags", tags(), "-ldflags=-s -w", "-o", wasmPath, pkg)
	cmd.Env = append(os.Environ(), "GOOS=js", "GOARCH=wasm")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("go build %s: %v\n%s", pkg, err, out)
	}

	if err := compress(wasmPath); err != nil {
		return err
	}
	if err := copyWasmExec(outDir); err != nil {
		return err
	}
	return report(wasmPath)
}

// copyWasmExec copies the toolchain's wasm_exec.js, the support file every Go
// wasm binary needs to start.
func copyWasmExec(outDir string) error {
	out, err := exec.Command("go", "env", "GOROOT").Output()
	if err != nil {
		return fmt.Errorf("go env GOROOT: %w", err)
	}
	src := filepath.Join(strings.TrimSpace(string(out)), "lib", "wasm", "wasm_exec.js")
	b, err := os.ReadFile(src)
	if err != nil {
		return fmt.Errorf("reading wasm_exec.js: %w", err)
	}
	return os.WriteFile(filepath.Join(outDir, "wasm_exec.js"), b, 0o644)
}

// compress writes path.zst and path.gz next to path.
func compress(path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	zf, err := os.Create(path + ".zst")
	if err != nil {
		return err
	}
	defer zf.Close()
	zw, err := zstd.NewWriter(zf, zstd.WithEncoderLevel(zstd.SpeedBestCompression))
	if err != nil {
		return err
	}
	if _, err := zw.Write(raw); err != nil {
		return err
	}
	if err := zw.Close(); err != nil {
		return err
	}

	gf, err := os.Create(path + ".gz")
	if err != nil {
		return err
	}
	defer gf.Close()
	gw, _ := gzip.NewWriterLevel(gf, gzip.BestCompression)
	if _, err := gw.Write(raw); err != nil {
		return err
	}
	return gw.Close()
}

// report prints the sizes and flags the Cloudflare Pages per-file cap, which
// is the number that decides how the web app can be hosted.
func report(wasmPath string) error {
	const pagesFileCap = 25 << 20 // Cloudflare Pages caps one file at 25 MiB

	var raw int64
	for _, suffix := range []string{"", ".zst", ".gz"} {
		fi, err := os.Stat(wasmPath + suffix)
		if err != nil {
			return err
		}
		if suffix == "" {
			raw = fi.Size()
		}
		fmt.Printf("  %-16s %8.1f MiB\n", filepath.Base(wasmPath+suffix), float64(fi.Size())/(1<<20))
	}

	if raw > pagesFileCap {
		fmt.Printf("\nmain.wasm is %.1f MiB, over Cloudflare Pages' %d MiB per-file cap.\n",
			float64(raw)/(1<<20), pagesFileCap>>20)
		fmt.Println("Serve it from a Worker or R2 instead; see web/README.md.")
	} else {
		fmt.Printf("\nmain.wasm is under Cloudflare Pages' %d MiB per-file cap.\n", pagesFileCap>>20)
	}
	fmt.Println("Serve the precompressed variants with Content-Encoding negotiation;")
	fmt.Println("this is a multi-megabyte difference on every first page load.")
	return nil
}
