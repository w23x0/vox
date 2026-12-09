package pluginhost

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// 安装只做最小的两种：从本地文件夹装（整个复制进插件目录），从一个地址装（下载 .zip 或 .tar.gz 解开后同样处理）。
// 同 id 的已装插件被替换（升级）；随 App 附带的插件不动，用户装的同 id 插件优先。

// MaxDownload 是从地址安装时最多下载多少字节。
const MaxDownload = 200 << 20

// installDir 把 src（根上有 plugin.json 的文件夹）复制进 root/<id>，替换已有的同 id 插件。返回装好的插件。
func installDir(root, src string) (Plugin, error) {
	m, err := ReadManifest(src)
	if err != nil {
		return Plugin{}, err
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return Plugin{}, err
	}
	tmp, err := os.MkdirTemp(root, ".install-")
	if err != nil {
		return Plugin{}, err
	}
	defer os.RemoveAll(tmp)
	if err := copyTree(src, tmp); err != nil {
		return Plugin{}, err
	}
	dst := filepath.Join(root, m.ID)
	old := dst + ".old"
	_ = os.RemoveAll(old)
	if _, err := os.Stat(dst); err == nil {
		if err := os.Rename(dst, old); err != nil {
			return Plugin{}, err
		}
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Rename(old, dst)
		return Plugin{}, err
	}
	_ = os.RemoveAll(old)
	return Plugin{Manifest: m, Dir: dst}, nil
}

// copyTree 复制普通文件和文件夹（保留权限位）。遇到符号链接等其他类型直接报错，不跟随。
func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		target := filepath.Join(dst, rel)
		info, err := d.Info()
		if err != nil {
			return err
		}
		switch {
		case d.IsDir():
			return os.MkdirAll(target, info.Mode().Perm()|0o700)
		case info.Mode().IsRegular():
			return copyFile(p, target, info.Mode().Perm())
		default:
			return fmt.Errorf("插件里有不支持的文件类型（符号链接等）：%s", rel)
		}
	})
}

func copyFile(src, dst string, perm fs.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	return writeFile(dst, in, perm)
}

func writeFile(dst string, r io.Reader, perm fs.FileMode) error {
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm|0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, r); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// installURL 下载 url（.zip 或 .tar.gz，按内容认），解开后按文件夹安装。清单可以在压缩包根上，或在唯一的顶层文件夹里。
func installURL(ctx context.Context, root, url string) (Plugin, error) {
	if !strings.HasPrefix(url, "https://") && !strings.HasPrefix(url, "http://") {
		return Plugin{}, errors.New("地址要以 http:// 或 https:// 开头")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return Plugin{}, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return Plugin{}, fmt.Errorf("下载失败：%w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return Plugin{}, fmt.Errorf("下载失败：%s", resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, MaxDownload+1))
	if err != nil {
		return Plugin{}, fmt.Errorf("下载失败：%w", err)
	}
	if len(data) > MaxDownload {
		return Plugin{}, fmt.Errorf("文件超过 %d MB", MaxDownload>>20)
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return Plugin{}, err
	}
	tmp, err := os.MkdirTemp(root, ".download-")
	if err != nil {
		return Plugin{}, err
	}
	defer os.RemoveAll(tmp)
	switch {
	case bytes.HasPrefix(data, []byte("PK\x03\x04")):
		err = unzip(data, tmp)
	case bytes.HasPrefix(data, []byte{0x1f, 0x8b}):
		err = untgz(data, tmp)
	default:
		err = errors.New("只支持 .zip 和 .tar.gz")
	}
	if err != nil {
		return Plugin{}, err
	}
	src := tmp
	if _, err := os.Stat(filepath.Join(src, ManifestFile)); err != nil {
		ents, _ := os.ReadDir(tmp)
		if len(ents) != 1 || !ents[0].IsDir() {
			return Plugin{}, fmt.Errorf("压缩包里找不到 %s（要在根上，或在唯一的顶层文件夹里）", ManifestFile)
		}
		src = filepath.Join(tmp, ents[0].Name())
	}
	return installDir(root, src)
}

// safeJoin 把压缩包里的路径接到 dir 下；绝对路径、带 .. 跳出去的一律拒绝。
func safeJoin(dir, name string) (string, error) {
	name = filepath.Clean(filepath.FromSlash(name)) // "./" → "."，就是 dir 本身
	if !filepath.IsLocal(name) {
		return "", fmt.Errorf("压缩包里有不安全的路径：%s", name)
	}
	return filepath.Join(dir, name), nil
}

func unzip(data []byte, dir string) error {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return fmt.Errorf("解压失败：%w", err)
	}
	for _, f := range zr.File {
		p, err := safeJoin(dir, f.Name)
		if err != nil {
			return err
		}
		mode := f.Mode()
		switch {
		case mode.IsDir():
			if err := os.MkdirAll(p, 0o755); err != nil {
				return err
			}
		case mode.IsRegular():
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				return err
			}
			r, err := f.Open()
			if err != nil {
				return err
			}
			err = writeFile(p, r, mode.Perm())
			r.Close()
			if err != nil {
				return err
			}
		default:
			return fmt.Errorf("压缩包里有不支持的文件类型（符号链接等）：%s", f.Name)
		}
	}
	return nil
}

func untgz(data []byte, dir string) error {
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("解压失败：%w", err)
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("解压失败：%w", err)
		}
		p, err := safeJoin(dir, h.Name)
		if err != nil {
			return err
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(p, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				return err
			}
			if err := writeFile(p, tr, fs.FileMode(h.Mode).Perm()); err != nil {
				return err
			}
		case tar.TypeXGlobalHeader:
		default:
			return fmt.Errorf("压缩包里有不支持的文件类型（符号链接等）：%s", h.Name)
		}
	}
}
