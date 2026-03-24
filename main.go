package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"math"
	"math/rand"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/alexflint/go-arg"

	"golang.org/x/image/draw"
	"golang.org/x/sync/errgroup"
)

const (
	LocationURL   = "https://wplace.live/?lat=%f&lng=%f&zoom=%d"
	TileURL       = "https://backend.wplace.live/files/s0/tiles/%d/%d.png"
	MaxEmbeds     = 10
	TileZoomLevel = 11
	TileWidth     = 1000
	TileHeight    = 1000
)

var MustBeTransparentColor = color.RGBA{R: 0xde, G: 0xfa, B: 0xce, A: 0xff} // #DEFACE

type Overlay struct {
	Tx, Ty, Px, Py int
	Name           string
	Image          image.Image
}

func overlayFromPath(path string) (*Overlay, error) {
	base := filepath.Base(path)
	filename, ok := strings.CutSuffix(base, ".png")
	if !ok {
		return nil, fmt.Errorf("not a PNG file: '%s'", base)
	}

	parts := strings.Split(filename, "_")
	if len(parts) < 5 {
		return nil, fmt.Errorf(
			"invalid filename format: '%s', expected format: NAME_TX_TY_PX_PY.png",
			filename,
		)
	}

	n := len(parts)

	parse := func(s, field string) (int, error) {
		v, err := strconv.Atoi(s)
		if err != nil {
			return 0, fmt.Errorf("failed to parse %s in '%s': %w", field, filename, err)
		}
		return v, nil
	}

	tx, err := parse(parts[n-4], "tx")
	if err != nil {
		return nil, err
	}

	ty, err := parse(parts[n-3], "ty")
	if err != nil {
		return nil, err
	}

	px, err := parse(parts[n-2], "px")
	if err != nil {
		return nil, err
	}

	py, err := parse(parts[n-1], "py")
	if err != nil {
		return nil, err
	}

	name := strings.Join(parts[:n-4], "_")
	if strings.TrimSpace(name) == "" {
		return nil, fmt.Errorf("invalid filename format: '%s', name cannot be empty", filename)
	}

	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("failed to open PNG '%s': %w", filename, err)
	}
	defer f.Close()

	img, err := png.Decode(f)
	if err != nil {
		return nil, fmt.Errorf("failed to decode PNG '%s': %w", filename, err)
	}

	return &Overlay{
		Tx:    tx,
		Ty:    ty,
		Px:    px,
		Py:    py,
		Name:  name,
		Image: img,
	}, nil
}

type TileCoord struct {
	X, Y int
}

var httpClient = &http.Client{
	Timeout: 15 * time.Second,
}

func downloadTile(x, y int) (image.Image, int, error) {
	url := fmt.Sprintf(TileURL, x, y)

	resp, err := httpClient.Get(url)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()

	// handle rate limit
	if resp.StatusCode == http.StatusTooManyRequests {
		retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"))
		return nil, retryAfter, fmt.Errorf("rate limited (429)")
	}

	if resp.StatusCode != http.StatusOK {
		return nil, 0, fmt.Errorf("tile %d,%d returned %d", x, y, resp.StatusCode)
	}

	img, err := png.Decode(resp.Body)
	if err != nil {
		return nil, 0, err
	}

	return img, 0, nil
}

func parseRetryAfter(v string) int {
	if v == "" {
		return 1
	}

	// seconds format (most common)
	if secs, err := strconv.Atoi(v); err == nil {
		return secs
	}

	// fallback
	return 1
}

func downloadTileWithRetry(x, y int, maxAttempts int) (image.Image, error) {
	var lastErr error

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		img, retryAfter, err := downloadTile(x, y)
		if err == nil {
			return img, nil
		}

		lastErr = err

		// If rate limited, respect server suggestion first
		if retryAfter > 0 {
			jitter := time.Duration(rand.Intn(50)) * time.Millisecond
			time.Sleep(time.Duration(retryAfter)*time.Second + jitter)
			continue
		}

		// exponential backoff fallback
		backoff := time.Duration(math.Pow(2, float64(attempt-1))) * 200 * time.Millisecond
		jitter := time.Duration(rand.Intn(150)) * time.Millisecond
		time.Sleep(backoff + jitter)
	}

	return nil, fmt.Errorf("tile %d,%d failed after %d attempts: %w", x, y, maxAttempts, lastErr)
}

func loadTiles(coords []TileCoord, goroutinesLimit int, maxAttempts int) (map[TileCoord]image.Image, error) {
	tiles := make(map[TileCoord]image.Image, len(coords))
	var mu sync.Mutex

	g := new(errgroup.Group)
	g.SetLimit(goroutinesLimit)

	for _, c := range coords {
		c := c

		g.Go(func() error {
			img, err := downloadTileWithRetry(c.X, c.Y, maxAttempts)
			if err != nil {
				return fmt.Errorf("tile %d,%d: %w", c.X, c.Y, err)
			}

			mu.Lock()
			tiles[c] = img
			mu.Unlock()

			return nil
		})
	}

	if err := g.Wait(); err != nil {
		return nil, err
	}

	return tiles, nil
}

type ChangedOverlay struct {
	Overlay *Overlay
	DiffPct float64
	Image   image.Image
}

func tilesToFetch(overlays []*Overlay) []TileCoord {
	tileSet := make(map[TileCoord]struct{})

	for _, overlay := range overlays {
		bounds := overlay.Image.Bounds()
		width := bounds.Dx()
		height := bounds.Dy()

		startX := overlay.Tx + overlay.Px/TileWidth
		startY := overlay.Ty + overlay.Py/TileHeight
		endX := overlay.Tx + (overlay.Px+width-1)/TileWidth
		endY := overlay.Ty + (overlay.Py+height-1)/TileHeight

		for y := startY; y <= endY; y++ {
			for x := startX; x <= endX; x++ {
				tileSet[TileCoord{X: x, Y: y}] = struct{}{}
			}
		}
	}

	tiles := make([]TileCoord, 0, len(tileSet))
	for t := range tileSet {
		tiles = append(tiles, t)
	}
	return tiles
}

func compareOverlay(overlay *Overlay, tiles map[TileCoord]image.Image) *ChangedOverlay {
	bounds := overlay.Image.Bounds()
	total := bounds.Dx() * bounds.Dy()
	diff := 0

	// --- build scaled diff image (3x) ---
	dst := image.NewRGBA(image.Rect(0, 0, bounds.Dx()*3, bounds.Dy()*3))

	for ry := bounds.Min.Y; ry < bounds.Max.Y; ry++ {
		for rx := bounds.Min.X; rx < bounds.Max.X; rx++ {
			absX := overlay.Tx*TileWidth + overlay.Px + rx
			absY := overlay.Ty*TileHeight + overlay.Py + ry

			tileX := absX / TileWidth
			tileY := absY / TileHeight
			localX := absX % TileWidth
			localY := absY % TileHeight

			tile, ok := tiles[TileCoord{X: tileX, Y: tileY}]
			if !ok {
				continue
			}

			oCol := color.RGBAModel.Convert(overlay.Image.At(rx, ry)).(color.RGBA)
			tCol := color.RGBAModel.Convert(tile.At(localX, localY)).(color.RGBA)

			changed := false

			switch {
			case oCol.A == 0:
				// ignore transparent
			case oCol.R == MustBeTransparentColor.R &&
				oCol.G == MustBeTransparentColor.G &&
				oCol.B == MustBeTransparentColor.B:
				// Must be transparent
				if tCol.A != 0 {
					diff++
					changed = true
				}
			default:
				if oCol != tCol {
					diff++
					changed = true
				}
			}

			// Draw the 3x3 block
			baseX := rx * 3
			baseY := ry * 3
			for dy := 0; dy < 3; dy++ {
				for dx := 0; dx < 3; dx++ {
					dst.Set(baseX+dx, baseY+dy, tCol) // current tile color
				}
			}

			if changed {
				dst.Set(baseX+1, baseY+1, oCol) // middle pixel = expected color
			}
		}
	}

	if diff == 0 {
		return nil
	}

	diffPct := (float64(diff) / float64(total)) * 100

	return &ChangedOverlay{
		Overlay: overlay,
		DiffPct: diffPct,
		Image:   dst,
	}
}

func saveImage(img image.Image, path string) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()

	return png.Encode(f, img)
}

func toLatLng(xTile, yTile, px, py int) (float64, float64) {
	n := math.Pow(2, float64(TileZoomLevel))

	pixelX := (float64(xTile) + (float64(px)+0.5)/float64(TileWidth)) / n
	pixelY := (float64(yTile) + (float64(py)+0.5)/float64(TileHeight)) / n

	lng := pixelX*360.0 - 180.0
	latRad := math.Atan(math.Sinh(math.Pi * (1 - 2*pixelY)))
	lat := latRad * 180.0 / math.Pi

	return lat, lng
}

func fromLatLng(lat, lng float64) (int, int, int, int) {
	latRad := lat * math.Pi / 180.0
	n := math.Pow(2, float64(TileZoomLevel))

	// global fractional tile coordinates
	x := (lng + 180.0) / 360.0 * n
	y := (1.0 - math.Asinh(math.Tan(latRad))/math.Pi) / 2.0 * n

	xTile := int(math.Floor(x))
	yTile := int(math.Floor(y))

	px := int(math.Floor((x - float64(xTile)) * float64(TileWidth)))
	py := int(math.Floor((y - float64(yTile)) * float64(TileHeight)))

	return xTile, yTile, px, py
}

func overlayCenter(overlay *Overlay) (xTile, yTile, px, py int) {
	b := overlay.Image.Bounds()
	width := b.Dx()
	height := b.Dy()

	// Center relative to the overlay's top-left pixel
	centerX := overlay.Px + width/2
	centerY := overlay.Py + height/2

	// Compute the absolute tile coordinates
	xTile = overlay.Tx + centerX/TileWidth
	yTile = overlay.Ty + centerY/TileHeight

	// Pixel offset within the tile
	px = centerX % TileWidth
	py = centerY % TileHeight

	return
}

func dynamicColor(diffPct float64) int {
	if diffPct <= 50 {
		// green to yellow
		r := int(255 * (diffPct / 50)) // 0->255
		g := 255                       // stay max green
		b := 0
		return (r << 16) | (g << 8) | b
	}
	// yellow to red
	r := 255
	g := int(255 * (1 - (diffPct-50)/50)) // 255->0
	b := 0
	return (r << 16) | (g << 8) | b
}

func sendWebhook(webhookURL string, changes []ChangedOverlay, scale int) error {
	for start := 0; start < len(changes); start += MaxEmbeds {
		end := start + MaxEmbeds
		if end > len(changes) {
			end = len(changes)
		}
		chunk := changes[start:end]

		if err := sendWebhookChunk(webhookURL, chunk, scale); err != nil {
			return err
		}
	}

	return nil
}

func sendWebhookChunk(webhookURL string, changes []ChangedOverlay, scale int) error {
	if len(changes) == 0 {
		return nil
	}

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	var embeds []map[string]any

	for i, ch := range changes {
		embed, imgBytes, fileName, err := createEmbed(ch, scale)
		if err != nil {
			return err
		}

		// attach image
		fileField := fmt.Sprintf("file%d", i)
		part, err := writer.CreateFormFile(fileField, fileName)
		if err != nil {
			return fmt.Errorf("create form file %s: %w", ch.Overlay.Name, err)
		}
		if _, err := part.Write(imgBytes); err != nil {
			return fmt.Errorf("write form file %s: %w", ch.Overlay.Name, err)
		}

		embeds = append(embeds, embed)
	}

	payload := map[string]any{"embeds": embeds}
	payloadJSON, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal payload: %w", err)
	}

	payloadPart, err := writer.CreateFormField("payload_json")
	if err != nil {
		return fmt.Errorf("create payload_json: %w", err)
	}
	if _, err := payloadPart.Write(payloadJSON); err != nil {
		return fmt.Errorf("write payload_json: %w", err)
	}

	if err := writer.Close(); err != nil {
		return fmt.Errorf("close writer: %w", err)
	}

	req, err := http.NewRequest("POST", webhookURL, &body)
	if err != nil {
		return fmt.Errorf("new request: %w", err)
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("send webhook: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("webhook returned status %d:\n%s", resp.StatusCode, strings.TrimSpace(string(bodyBytes)))
	}

	return nil
}

func createEmbed(ch ChangedOverlay, scale int) (map[string]any, []byte, string, error) {
	img := ch.Image

	// scale image if needed
	if scale > 1 {
		b := img.Bounds()
		dst := image.NewRGBA(image.Rect(0, 0, b.Dx()*scale, b.Dy()*scale))
		draw.NearestNeighbor.Scale(dst, dst.Bounds(), img, b, draw.Over, nil)
		img = dst
	}

	fileName := fmt.Sprintf("%s.png", ch.Overlay.Name)

	// encode image to PNG
	var imgBuf bytes.Buffer
	if err := png.Encode(&imgBuf, img); err != nil {
		return nil, nil, "", fmt.Errorf("encode image %s: %w", ch.Overlay.Name, err)
	}

	lat, lng := toLatLng(overlayCenter(ch.Overlay))

	embed := map[string]any{
		"title":       ch.Overlay.Name,
		"description": fmt.Sprintf(LocationURL, lat, lng, 16),
		"timestamp":   time.Now().Format(time.RFC3339),
		"color":       dynamicColor(ch.DiffPct),
		"image": map[string]any{
			"url": "attachment://" + fileName,
		},
	}

	return embed, imgBuf.Bytes(), fileName, nil
}

func getOverlays(OverlaysDir string) ([]*Overlay, error) {
	var overlays []*Overlay
	err := filepath.Walk(OverlaysDir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		if !strings.HasSuffix(path, ".png") {
			return nil
		}
		overlay, err := overlayFromPath(path)
		if err != nil {
			fmt.Fprintln(os.Stderr, "Failed to parse overlay skipping:", err)
			return nil
		}
		overlays = append(overlays, overlay)
		return nil
	})
	return overlays, err
}

func detectChangedOverlays(overlays []*Overlay, tiles map[TileCoord]image.Image, lastDiff map[string]float64) []ChangedOverlay {
	var changed []ChangedOverlay

	for _, overlay := range overlays {
		ch := compareOverlay(overlay, tiles)
		if ch == nil {
			continue
		}

		if lastDiff != nil {
			last, ok := lastDiff[overlay.Name]

			if !ok {
				lastDiff[overlay.Name] = ch.DiffPct
				continue
			}

			if math.Abs(last-ch.DiffPct) < 0.01 {
				continue
			}

			lastDiff[overlay.Name] = ch.DiffPct
		}

		changed = append(changed, *ch)
	}

	return changed
}

func checkOverlays(cfg *Config, lastDiff map[string]float64) {
	overlays, err := getOverlays(cfg.OverlaysDir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "Failed to get overlays:", err)
		return
	}

	if len(overlays) == 0 {
		fmt.Println("No overlays found!")
		return
	}

	tileCoords := tilesToFetch(overlays)

	fmt.Printf("%d overlays found (%d tiles):\n", len(overlays), len(tileCoords))

	tiles, err := loadTiles(tileCoords, cfg.DownloadConcurrency, cfg.MaxDownloadAttempts)
	if err != nil {
		fmt.Fprintln(os.Stderr, "Failed to load tiles:", err)
		return
	}

	changed := detectChangedOverlays(overlays, tiles, lastDiff)

	if len(changed) == 0 {
		fmt.Println("No changes detected!")
		return
	}

	if !cfg.DryRun {
		if err := sendWebhook(cfg.WebhookURL, changed, cfg.Scale); err != nil {
			fmt.Fprintln(os.Stderr, "Failed to send webhook:", err)
			return
		}
	}

	fmt.Printf("%d overlays changed:\n", len(changed))
	for _, c := range changed {
		fmt.Printf("- %s (%.2f%% difference)\n", c.Overlay.Name, c.DiffPct)
	}
}

type Config struct {
	WebhookURL          string `arg:"--webhook,env:WEBHOOK,required" help:"Discord webhook URL"`
	OverlaysDir         string `arg:"--overlays,env:OVERLAYS" default:"overlays" help:"Path to the directory containing overlay images"`
	DryRun              bool   `arg:"--dry-run,env:DRY_RUN" default:"false" help:"Suppress webhook notifications"`
	IntervalMin         int    `arg:"--interval,env:INTERVAL" default:"0" help:"Recheck interval in minutes (0 = run once)"`
	Scale               int    `arg:"--scale,env:SCALE" default:"4" help:"Scale factor for diff images"`
	MaxDownloadAttempts int    `arg:"--attempts,env:ATTEMPTS" default:"4" help:"Max download attempts per tile"`
	DownloadConcurrency int    `arg:"--concurrency,env:CONCURRENCY" default:"8" help:"Max concurrent tile downloads"`
}

func loadConfig() (*Config, error) {
	var cfg Config
	disablePrefix := false
	if env, ok := os.LookupEnv("WGA_ENV_NO_PREFIX"); ok {
		disablePrefix, _ = strconv.ParseBool(env)
	}
	envPrefix := "WGA_"
	if disablePrefix {
		envPrefix = ""
	}

	p, err := arg.NewParser(arg.Config{
		Program:   "wplace-grief-alert",
		EnvPrefix: envPrefix,
	}, &cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to create parser: %w", err)
	}
	p.MustParse(os.Args[1:])
	return &cfg, nil
}

func main() {
	cfg, err := loadConfig()
	if err != nil {
		fmt.Fprintln(os.Stderr, "Failed to load config:", err)
		os.Exit(1)
	}

	if cfg.IntervalMin > 0 {
		fmt.Printf("Checking overlays every %d minutes...\n", cfg.IntervalMin)

		ticker := time.NewTicker(time.Duration(cfg.IntervalMin) * time.Minute)
		defer ticker.Stop()

		lastDiff := make(map[string]float64)

		for {
			checkOverlays(cfg, lastDiff)
			<-ticker.C
		}
	} else {
		fmt.Println("Checking overlays once...")
		checkOverlays(cfg, nil)
	}
}
