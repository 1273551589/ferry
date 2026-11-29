package main

import (
	"fmt"
	"os"

	"github.com/sleep/ferry/internal/web"
)

func main() {
	m, err := web.QRMatrix(os.Args[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, "encode:", err)
		os.Exit(1)
	}
	// 输出 PGM，静区按 4 模块补，缩放到 8 像素/模块
	const scale, border = 8, 4
	n := len(m)
	size := (n + border*2) * scale
	fmt.Printf("P5\n%d %d\n255\n", size, size)
	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			mx := x/scale - border
			my := y/scale - border
			dark := false
			if mx >= 0 && my >= 0 && mx < n && my < n {
				dark = m[my][mx]
			}
			if dark {
				os.Stdout.Write([]byte{0})
			} else {
				os.Stdout.Write([]byte{255})
			}
		}
	}
}
