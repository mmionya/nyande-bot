package bot

import (
	"image"
	"image/color"
	"image/draw"
	"strings"
	"unicode/utf8"

	"golang.org/x/image/font"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
)

func wrapTelegramText(value string, face font.Face, maximumWidth, maximumLines int) []string {
	words := strings.Fields(value)
	lines := make([]string, 0, maximumLines)
	current := ""
	for len(words) > 0 && len(lines) < maximumLines {
		word := words[0]
		words = words[1:]
		candidate := word
		if current != "" {
			candidate = current + " " + word
		}
		if font.MeasureString(face, candidate).Ceil() <= maximumWidth {
			current = candidate
			continue
		}
		if current != "" {
			lines = append(lines, current)
			current = ""
			words = append([]string{word}, words...)
			continue
		}
		part, rest := splitTelegramWord(word, face, maximumWidth)
		lines = append(lines, part)
		if rest != "" {
			words = append([]string{rest}, words...)
		}
	}
	if current != "" && len(lines) < maximumLines {
		lines = append(lines, current)
	}
	if len(words) > 0 && len(lines) > 0 {
		last := strings.TrimSpace(lines[len(lines)-1])
		for last != "" && font.MeasureString(face, last+"…").Ceil() > maximumWidth {
			_, size := utf8.DecodeLastRuneInString(last)
			last = strings.TrimSpace(last[:len(last)-size])
		}
		lines[len(lines)-1] = last + "…"
	}
	return lines
}

func splitTelegramWord(word string, face font.Face, maximumWidth int) (string, string) {
	cut := 0
	for index := range word {
		if index == 0 {
			continue
		}
		if font.MeasureString(face, word[:index]).Ceil() > maximumWidth {
			break
		}
		cut = index
	}
	if cut == 0 {
		_, cut = utf8.DecodeRuneInString(word)
	}
	return word[:cut], word[cut:]
}

func mustOpenTypeFont(data []byte) *opentype.Font {
	parsed, err := opentype.Parse(data)
	if err != nil {
		panic(err)
	}
	return parsed
}

func drawText(destination draw.Image, face font.Face, x, baseline int, value string, shade color.Color) {
	drawer := font.Drawer{Dst: destination, Src: image.NewUniform(shade), Face: face, Dot: fixed.P(x, baseline)}
	drawer.DrawString(value)
}

func drawLine(destination *image.RGBA, x0, y0, x1, y1 int, shade color.RGBA, width int) {
	dx, dy := abs(x1-x0), -abs(y1-y0)
	sx := -1
	if x0 < x1 {
		sx = 1
	}
	sy := -1
	if y0 < y1 {
		sy = 1
	}
	err := dx + dy
	for {
		drawCircle(destination, x0, y0, max(1, width/2), shade)
		if x0 == x1 && y0 == y1 {
			break
		}
		twice := 2 * err
		if twice >= dy {
			err += dy
			x0 += sx
		}
		if twice <= dx {
			err += dx
			y0 += sy
		}
	}
}
