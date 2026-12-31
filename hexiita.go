package main

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"encoding/xml"
	"errors"
	"flag"
	"fmt"
	"image"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/nfnt/resize"

	_ "image/png"
)

// サムネイル画像のMax width [px]
const (
	MaxThumbnailWidthPx = 300
	// ブログの本文列は内寸 948px までなので、2倍DPRの画面が要求する device px の下限。
	// 1200px だと 3000〜4000px のスクショ・draw.io 図の文字が潰れる (#56)
	MaxImageWidth = 1920
)

var fileNameMap = map[string]int{}

// 連載への所属。値がそのまま連載名として表示されるので、連載ごとに表記を揃える。
// フラグは位置引数より前に置く必要がある（Goのflagは最初の非フラグ引数で解釈を止める）
var (
	series  = flag.String("series", "", `連載名。指定すると series フロントマターを出力する（例: -series "Go1.27リリース"）`)
	isIndex = flag.Bool("index", false, "連載の索引記事として インデックス タグを足す")
)

// 表示は「連載：<値>」になるので、値の末尾に「連載」「企画」を付けると
// 「連載：サーバレス連載」と重複する。既存71連載はいずれも付けていない
var redundantSuffix = []string{"連載", "企画", "シリーズ"}

// 連載名としてありがちな崩れを警告する。止めはしない（新しい命名の余地は残す）
func warnSeriesName(name string) {
	for _, s := range redundantSuffix {
		if strings.HasSuffix(name, s) {
			fmt.Fprintf(os.Stderr, "warning: series %q の末尾の「%s」は不要です。表示は「連載：%s」になります\n", name, s, name)
		}
	}
}

type HexoMeta struct {
	Title     string
	Date      string // like: 2020/07/16 10:49:27
	PostID    string
	Tags      []string
	Category  string
	Series    string // 連載名。空なら series 行そのものを出さない
	Thumbnail string
	Author    string
	Lede      string
}

func (m HexoMeta) WriteHeader(w io.Writer) error {
	_, _ = fmt.Fprintln(w, "---")
	// タイトルを転載した際に副題が取り消し線にならないよう、出力時だけ全角にする。
	_, _ = fmt.Fprintf(w, "title: %s\n", strings.ReplaceAll(m.Title, "~", "～"))
	_, _ = fmt.Fprintf(w, "date: %s\n", m.Date)
	_, _ = fmt.Fprintf(w, "postid: %s\n", m.PostID)
	_, _ = fmt.Fprintf(w, "tags:\n")
	for _, tag := range m.Tags {
		_, _ = fmt.Fprintf(w, "  - %s\n", tag)
	}
	_, _ = fmt.Fprintf(w, "categories:\n")
	_, _ = fmt.Fprintf(w, "  - %s\n", m.Category)
	// 連載に属さない記事の方が多いので、指定が無いときは行ごと出さない。
	// 空の series: を置くと未記入なのか非連載なのか区別が付かなくなる
	if m.Series != "" {
		_, _ = fmt.Fprintf(w, "series: %s\n", m.Series)
	}
	_, _ = fmt.Fprintf(w, "thumbnail: %s\n", m.Thumbnail)
	_, _ = fmt.Fprintf(w, "author: %s\n", m.Author)
	_, _ = fmt.Fprintf(w, "lede: %s\n", m.Lede)
	_, _ = fmt.Fprintln(w, "---")
	return nil
}

func main() {

	flag.Parse()
	args := flag.Args()

	if len(args) == 0 {
		log.Fatal("url argument is required")
	}

	url := args[0]
	if url == "" {
		log.Fatal("URL is required variable")
	}

	if *series != "" {
		warnSeriesName(*series)
	}
	if *isIndex && *series == "" {
		log.Fatal("-index には -series も必要です。索引は連載に属していないと連載名から辿れません")
	}

	var postID = "a"

	var ymd string
	if len(args) == 1 {
		ymd = time.Now().Format("20060102")
		fmt.Println("ymd is", ymd)
	} else {
		arg := args[1]
		if len(arg) == 9 {
			ymd = arg[0:8]
			postID = arg[8:]
		} else {
			ymd = arg
		}
	}

	fmt.Println(ymd, postID)
	year := ymd[0:4]

	if len(ymd) != 8 {
		log.Fatal("ymd must be YYYYMMDD format")
	}
	ymd = ymd + postID

	ymdTime, err := time.Parse("20060102", ymd[0:8])
	if err != nil {
		log.Fatal("ymd is invalid format")
	}

	blogRoot := filepath.Join(".", "source")
	postRoot := filepath.Join(blogRoot, "_posts", year)
	imageRoot := filepath.Join(blogRoot, "images", year, ymd)

	if err := os.MkdirAll(postRoot, 0777); err != nil {
		log.Fatal("mkdir post dir", err)
	}
	if err := os.MkdirAll(imageRoot, 0777); err != nil {
		fmt.Println("mkdir image dir", err)
	}

	var (
		articleFileName string // 本文をパースしてから決定
		title           string
		author          string
		tags            []string
		lede            string
		thumbnailExt    string // png, jpeg
		thumbnail       = true // 初回の画像をサムネイルにする
	)

	if !strings.HasSuffix(url, ".md") {
		url = url + ".md"
	}

	hc := &http.Client{Transport: &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
	}}

	resp, err := hc.Get(url)
	if err != nil {
		log.Fatal("cannot access qiita url page", err)
	}
	defer resp.Body.Close()

	lineNo := 0
	scanner := bufio.NewScanner(resp.Body)
	var hexoArticleContents []string

	for scanner.Scan() {
		line := scanner.Text()
		lineNo++

		if 1 <= lineNo && lineNo <= 6 {
			if strings.HasPrefix(line, "title") {
				title = line[len("title: "):]

				// https://github.com/laqiiz/hexiita/issues/18
				escapedTitle := strings.ReplaceAll(title, "/", "／")
				//#44 コロンもエスケープが必要
				escapedTitle = strings.ReplaceAll(escapedTitle, ":", "：")

				articleFileName = filepath.Join(postRoot, ymd+"_"+strings.ReplaceAll(escapedTitle, " ", "_")+".md")
			}
			if strings.HasPrefix(line, "tags") {
				tags = strings.Split(line[len("tags: "):], " ")
			}
			if strings.HasPrefix(line, "author") {
				author = line[len("author: "):]
			}
			continue
		}

		if 6 < lineNo && lineNo < 14 {
			if strings.Trim(line, " ") != "" && !strings.HasPrefix(line, "#") {
				regex := regexp.MustCompile(`\(.*\)`) // リンクがLedeに出ると可読性に欠けるので削除
				simpleLine := regex.ReplaceAllString(line, "")
				lede = lede + strings.ReplaceAll(simpleLine, "**", "") // BOLDは削除しておく
				lede = strings.ReplaceAll(lede, "\"", "")              // ダブルクォートを削除
			}
		}

		articleImage, err := ExtractImageURL(line)
		if err != nil {
			log.Fatalf("image link parse: %v: %s", err, line)
		}

		if articleImage.HasImage {
			articleImage.MaxWidthPx = MaxImageWidth
			count := fileNameMap[articleImage.FileName]
			count++
			fileNameMap[articleImage.FileName] = count
			if count > 1 {
				// #16
				ext := filepath.Ext(articleImage.FileName)
				fileName := strings.Replace(articleImage.FileName, ext, "", 1)
				articleImage.FileName = fileName + "_" + strconv.Itoa(count) + ext
			}

			a, err := download(imageRoot, articleImage)
			if err != nil {
				log.Fatal("download image: ", err)
			}
			articleImage = a

			if thumbnail {
				if err := downloadWithThumbnail(imageRoot, articleImage); err != nil {
					log.Fatal("download thumbnail image: ", err)
				}
				thumbnailExt = filepath.Ext(articleImage.FileName)
				thumbnail = false
			}

			// Alt textはHexoで表示されてしまうのでなしにする。本当はあった方が良いとは思う
			hexoArticleContents = append(hexoArticleContents, articleImage.Prefix+ImageTag(path.Join("/images", year, ymd, "", articleImage.FileName), articleImage)+articleImage.Suffix)
			continue
		}

		// 名前付きのCode Block
		if strings.HasPrefix(line, "```") {
			line = strings.Replace(line, ":", " ", 1)
		}

		hexoArticleContents = append(hexoArticleContents, line)
	}

	if lineNo == 0 {
		// URL不正？
		log.Fatal("Specific URL page does not exists payload: ", url)
	}

	if len(tags) == 1 {
		tags = append([]string{"Programming"}, tags...)
	}

	var category string
	updateTags := tags
	for i, tag := range tags {
		if strings.ToLower(tag) == "infrastructure" {
			category = "Infrastructure"
			updateTags = remove(tags, i)
		} else if strings.ToLower(tag) == "programming" || IsProgrammingCategory(tag) {
			category = "Programming"
			updateTags = remove(tags, i)
		} else if IsDBCategory(tag) {
			category = "DB"
			updateTags = remove(tags, i)
		} else if strings.ToLower(tag) == "culture" {
			category = "Culture"
			updateTags = remove(tags, i)
		} else if strings.ToLower(tag) == "datascience" {
			category = "DataScience"
			updateTags = remove(tags, i)
		} else if strings.ToLower(tag) == "iot" {
			category = "IoT"
			updateTags = remove(tags, i)
		}
	}
	if category == "" {
		category = "Infrastructure"
	}

	// 索引はタグで見分ける。これが無いと連載ナビから索引に戻れなくなる
	if *isIndex {
		updateTags = append(updateTags, "インデックス")
	}

	metaTitle := title
	if !strings.HasPrefix(title, `"`) {
		metaTitle = `"` + metaTitle + `"`
	}

	// 既存記事はすべてクォート付きで揃っている。CI/CD のように記号を含む
	// 連載名があるので、クォートしないとYAMLの解釈に左右される
	metaSeries := *series
	if metaSeries != "" && !strings.HasPrefix(metaSeries, `"`) {
		metaSeries = `"` + metaSeries + `"`
	}

	hexoMeta := &HexoMeta{
		Title:     metaTitle,
		Date:      ymdTime.Format("2006/01/02 15:04:05"),
		PostID:    postID,
		Tags:      updateTags,
		Category:  category,
		Series:    metaSeries,
		Thumbnail: path.Join("/images", year, ymd, "thumbnail"+thumbnailExt),
		Author:    author,
		Lede:      "\"" + lede + "\"",
	}

	file, err := os.OpenFile(articleFileName, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0666)
	if err != nil {
		log.Fatalf("create post file(%s): %v", articleFileName, err)
	}
	defer file.Close()

	if err = hexoMeta.WriteHeader(file); err != nil {
		log.Fatal("write hexo header: ", err)
	}

	// 本文の出力
	for _, line := range tightenLists(hexoArticleContents) {
		_, err := file.Write([]byte(line))
		if err != nil {
			log.Fatal("save post file: ", err)
		}
		fmt.Fprintln(file) // 改行
	}

	fmt.Println("finished")
}

var hc = &http.Client{Transport: &http.Transport{
	TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
}}

func download(dir string, articleImage *ArticleImage) (*ArticleImage, error) {
	imgResp, err := hc.Get(articleImage.URL)
	if err != nil {
		return nil, fmt.Errorf("cannot access image url: %w", err)
	}
	defer imgResp.Body.Close()

	img, err := io.ReadAll(imgResp.Body)
	if err != nil {
		return nil, err
	}

	// ファイル名は中身に合わせてから開く。拡張子だけ .png で中身が AVIF のファイルが
	// できると、GitHub Pages が AVIF を image/png として配ることになる (#54)
	articleImage.FileName = correctFileName(articleImage.FileName, img)

	file, err := os.OpenFile(filepath.Join(dir, articleImage.FileName), os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0666)
	if err != nil {
		return nil, fmt.Errorf("create image file: %w", err)
	}
	defer file.Close()

	ext := normalizeExt(filepath.Ext(articleImage.FileName))

	if ext == ".avif" {
		// Go 標準は AVIF を読めずエンコーダも無いのでリサイズできない。寸法だけ読んで
		// 原本をそのまま出す。ブログ側は width / height を必須にしている (#54)
		if w, h, ok := avifSize(img); ok {
			articleImage.Width = w
			articleImage.Height = h
			if articleImage.MaxWidthPx != 0 && w > articleImage.MaxWidthPx {
				fmt.Fprintf(os.Stderr, "warning: %s は幅 %dpx で上限の %dpx を超えるが、AVIF はリサイズできない\n", articleImage.FileName, w, articleImage.MaxWidthPx)
			}
		} else {
			fmt.Fprintf(os.Stderr, "warning: %s の寸法を読めなかった。width / height を手で入れる必要がある\n", articleImage.FileName)
		}
		if _, err = io.Copy(file, bytes.NewBuffer(img)); err != nil {
			return nil, fmt.Errorf("write avif image file to local: %w", err)
		}
		return articleImage, nil
	}

	if articleImage.MaxWidthPx != 0 && ext != ".svg" { // svg の場合はresize不要
		// resize target
		imgSrc, _, err := image.Decode(bytes.NewBuffer(img))
		if err != nil {
			if errors.Is(err, image.ErrFormat) {
				// オリジナルを出力にフォールバック
				if _, err = io.Copy(file, bytes.NewBuffer(img)); err != nil {
					return nil, fmt.Errorf("fallback write image file to local: %w", err)
				}
				return articleImage, nil
			}
			fmt.Fprintf(os.Stderr, "%+v\n", articleImage)
			return nil, err
		}

		width := imgSrc.Bounds().Max.X - imgSrc.Bounds().Min.X

		articleImage.Width = width
		articleImage.Height = imgSrc.Bounds().Max.Y - -imgSrc.Bounds().Min.Y

		if width > articleImage.MaxWidthPx {
			resizedImg := resize.Resize(uint(articleImage.MaxWidthPx), 0, imgSrc, resize.Lanczos3)

			articleImage.Width = resizedImg.Bounds().Max.X - resizedImg.Bounds().Min.X
			articleImage.Height = resizedImg.Bounds().Max.Y - resizedImg.Bounds().Min.Y

			if ext == ".jpg" {
				// 100 は容量が90の倍になるだけで見た目が変わらない。1920px の 90 は
				// 1200px の 100 より軽い（229KB 対 250KB の実測）(#56)
				return articleImage, jpeg.Encode(file, resizedImg, &jpeg.Options{Quality: 90})
			} else if ext == ".png" {
				return articleImage, png.Encode(file, resizedImg)
			} else if ext == ".gif" {
				return articleImage, gif.Encode(file, resizedImg, &gif.Options{})
			} else {
				fmt.Fprintf(os.Stderr, "unknown extention: %s\n", articleImage.FileName)
			}
		}
	}

	// Originalをそのまま利用
	if _, err = io.Copy(file, bytes.NewBuffer(img)); err != nil {
		return nil, fmt.Errorf("write image file to local: %w", err)
	}
	return articleImage, nil
}

func downloadWithThumbnail(dir string, articleImage *ArticleImage) error {
	thumbnailImage := &ArticleImage{
		URL:        articleImage.URL,
		FileName:   "thumbnail" + filepath.Ext(articleImage.FileName), // パスを書き換え
		HasImage:   articleImage.HasImage,
		MaxWidthPx: MaxThumbnailWidthPx,
	}

	_, err := download(dir, thumbnailImage)
	return err
}

type ArticleImage struct {
	URL        string
	FileName   string
	AltText    string
	HasImage   bool
	MaxWidthPx int
	Width      int
	Height     int
	// 表のセルのように画像が行の一部のとき、画像の前後を残さないと行の構造が壊れる
	Prefix string
	Suffix string
	// 原稿の width 指定。表示サイズを原稿どおりに保つため、実寸より優先する
	DisplayWidth int
}

type XMLImage struct {
	URL      string `xml:"src,attr"`
	FileName string `xml:"alt,attr"`
	Width    string `xml:"width,attr"`
}

func ExtractImageURL(line string) (*ArticleImage, error) {
	// 2パターン
	// ![alt text](https:///qiita-image-store.s3.ap-northeast-1.amazonaws.com/hogehoge)
	// <img src="https:///qiita-image-store.s3.ap-northeast-1.amazonaws.com/hogehoge" width="800" height="300" alt="alt text">

	if strings.Contains(line, "![") && strings.Contains(line, "](") {

		nameStart := strings.Index(line, "![") + 2
		nameEnd := strings.Index(line[nameStart:], "]") + nameStart
		fileName := line[nameStart:nameEnd]

		// ファイル名に空白が含まれている場合は、アンダースコアに変換
		fileName = strings.ReplaceAll(fileName, " ", "_")

		if len(fileName) > 100 {
			// クリップボードから直接貼り付けたときに、意味のない長いファイル名になるので短くする
			fileName = fileName[:15] + filepath.Ext(fileName)
		}

		start := strings.Index(line[nameEnd:], "https") + nameEnd
		end := strings.Index(line[start:], ")") + start
		url := line[start:end]

		// https://github.com/laqiiz/hexiita/issues/22
		// ![2020-09-23_20h26_14.png](https://qiita-image-store.s3.ap-northeast-1.amazonaws.com/0/717995/8e698035-ea79-cf21-ce93-f70b770e0e15.png "実装した画面")
		url = strings.Split(url, " ")[0]

		altText := fileName
		if len(strings.Split(url, " ")) > 1 {
			altText = strings.Split(url, " ")[1]
		}

		// 拡張子がない場合はURLから取得
		if filepath.Ext(fileName) == "" {
			fileName = fileName + filepath.Ext(url)
		}

		return &ArticleImage{
			URL:      url,
			FileName: fileName,
			AltText:  altText,
			HasImage: true,
			Prefix:   line[:nameStart-2],
			Suffix:   line[end+1:],
		}, nil
	}

	if strings.Contains(line, "<img") && strings.Contains(line, "src=") {

		tagStart := strings.Index(line, "<img")
		tagEnd := strings.Index(line[tagStart:], ">") + tagStart + 1
		xmlElm := line[tagStart:tagEnd] + "</img>" // XMLパースのためにタグを追加

		var xi XMLImage
		if err := xml.Unmarshal([]byte(xmlElm), &xi); err != nil {
			return nil, fmt.Errorf("image xml tag parse: %w", err)
		}

		// ファイル名に空白が含まれている場合は、アンダースコアに変換
		fileName := strings.ReplaceAll(xi.FileName, " ", "_")

		if fileName == "" {
			fileName = strings.Replace(strings.Split(xi.URL, "/")[len(strings.Split(xi.URL, "/"))-1], "https://", "", 1)
		}

		// もしaltタグに拡張子がない場合は、補填
		if filepath.Ext(fileName) == "" {
			fileName = fileName + filepath.Ext(xi.URL)
		}

		displayWidth, _ := strconv.Atoi(strings.TrimSuffix(xi.Width, "px"))

		return &ArticleImage{
			URL:          xi.URL,
			FileName:     fileName,
			AltText:      xi.FileName,
			HasImage:     true,
			Prefix:       line[:tagStart],
			Suffix:       line[tagEnd:],
			DisplayWidth: displayWidth,
		}, nil
	}

	return &ArticleImage{
		URL:      "",
		FileName: "",
		HasImage: false,
	}, nil
}

func ImageTag(src string, a *ArticleImage) string {
	if a.Width == 0 {
		return fmt.Sprintf(`<img src="%s" alt="%s" loading="lazy">`, src, a.AltText)
	}
	width, height := a.Width, a.Height
	if a.DisplayWidth > 0 {
		width = a.DisplayWidth
		height = int(math.Round(float64(a.Height) * float64(a.DisplayWidth) / float64(a.Width)))
	}
	return fmt.Sprintf(`<img src="%s" alt="%s" width="%d" height="%d" loading="lazy">`, src, a.AltText, width, height)
}

func remove(slice []string, s int) []string {
	return append(slice[:s], slice[s+1:]...)
}

// pgm list
var pgm = map[string]bool{
	"go":     true,
	"golang": true,
	"python": true,
	"ruby":   true,
	"r":      true,
	"scala":  true,
	"java":   true,
	"c":      true,
	"clang":  true,
	"c++":    true,
	"shell":  true,
}

func IsProgrammingCategory(tag string) bool {
	return pgm[strings.ToLower(tag)]
}

var db = map[string]bool{
	"sql": true,
	"db":  true,
	"rdb": true,
}

func IsDBCategory(tag string) bool {
	return db[strings.ToLower(tag)]
}
