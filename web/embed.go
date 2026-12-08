// Package web 将编译后的前端静态资源内嵌至单二进制发行包中。
package web

import (
	"embed"
	"io/fs"
)

// rawDist 保存编译期内嵌的 web/dist 前端静态产物。
//
//go:embed all:dist
var rawDist embed.FS

// DistFS 返回以 dist/ 为根的内嵌前端只读文件系统；若尚未构建 index.html 则返回 nil。
func DistFS() fs.FS {
	sub, err := fs.Sub(rawDist, "dist")
	if err != nil {
		return nil
	}
	f, err := sub.Open("index.html")
	if err != nil {
		return nil
	}
	_ = f.Close()
	return sub
}
