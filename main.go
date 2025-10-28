package main

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/gofiber/fiber/v2"
)

// ---------- Configuration ----------
const (
	DefaultPort         = "3000"
	SafeFraction        = 0.70   // fraction of measured upload usable for media
	AudioReserveKbps    = 256    // reserve for audio + overhead
	MinVideoKbps        = 2500   // minimum video kbps for decent 1080p60
	MaxVideoKbps        = 8000   // cap (YouTube recommends up to ~9000 for 1080p60)
	SpeedReportTimeout  = 30 * time.Second // if no recent reports, don't auto-scale down aggressively
	ScaleCheckInterval  = 8 * time.Second  // how often to evaluate adjusting bitrate
	DropConsecutive     = 2                 // require consecutive low readings before lowering bitrate
	DefaultFPS          = 60
	KeyframeIntervalSec = 2 // gop size = fps * KeyframeIntervalSec => g = 120 for 60fps
)
// -----------------------------------

var (
	ffmpegMutex sync.Mutex
	ffmpegCmd   *exec.Cmd
	ctxCancel   context.CancelFunc
	logBuf      bytes.Buffer
	startedAt   time.Time

	lastMeasuredMbps float64
	lastReportAt     time.Time
	recentDrops      int

	currentVideoKbps int
)

// appendLog writes to server log buffer and stdout
func appendLog(format string, a ...interface{}) {
	msg := fmt.Sprintf(format, a...)
	log.Println(msg)
	logBuf.WriteString(time.Now().Format("2006-01-02 15:04:05 ") + msg + "\n")
	if logBuf.Len() > 300000 {
		b := logBuf.Bytes()
		half := len(b) / 2
		logBuf.Reset()
		logBuf.Write(b[half:])
	}
}

type startRequest struct {
	StreamKey   string  `json:"streamKey"`
	VideoURL    string  `json:"videoUrl"`
	Orientation string  `json:"orientation"`
	Mode        string  `json:"mode"`
	ExtraArgs   string  `json:"extraArgs"`
	ClientMbps  float64 `json:"clientMbps"`
	Resolution  string  `json:"resolution"`
}

func main() {
	app := fiber.New()
	publicDir := filepath.Join(".", "public")
	app.Static("/", publicDir)

	// Start streaming
	app.Post("/start", func(c *fiber.Ctx) error {
		var req startRequest
		if err := c.BodyParser(&req); err != nil {
			return c.Status(400).SendString("invalid request: " + err.Error())
		}
		if req.StreamKey == "" || req.VideoURL == "" {
			return c.Status(400).SendString("streamKey and videoUrl required")
		}

		if req.ClientMbps > 0 {
			lastMeasuredMbps = req.ClientMbps
			lastReportAt = time.Now()
		}

		ffmpegMutex.Lock()
		defer ffmpegMutex.Unlock()
		if ffmpegCmd != nil {
			return c.SendString("stream already running")
		}

		initialKbps := computeVideoKbps(lastMeasuredMbps)
		currentVideoKbps = initialKbps

		rtmpUrl := fmt.Sprintf("rtmp://a.rtmp.youtube.com/live2/%s", req.StreamKey)

		args := []string{"-re", "-stream_loop", "-1", "-i", req.VideoURL}

		if req.Orientation == "transpose1" {
			args = append(args, "-vf", "transpose=1")
		} else if req.Orientation == "transpose2" {
			args = append(args, "-vf", "transpose=2")
		}

		gop := strconv.Itoa(DefaultFPS * KeyframeIntervalSec)
		videoBitrateArg := fmt.Sprintf("%dk", currentVideoKbps)

		args = append(args,
			"-r", strconv.Itoa(DefaultFPS),
			"-g", gop,
			"-c:v", "libx264",
			"-preset", "veryfast",
			"-tune", "zerolatency",
			"-b:v", videoBitrateArg,
			"-minrate", videoBitrateArg,
			"-maxrate", videoBitrateArg,
			"-bufsize", strconv.Itoa(currentVideoKbps*2)+"k",
			"-c:a", "aac",
			"-b:a", "128k",
			"-pix_fmt", "yuv420p",
			"-f", "flv", rtmpUrl,
		)

		if req.ExtraArgs != "" {
			extra := splitArgs(req.ExtraArgs)
			if len(args) >= 1 {
				pos := len(args) - 2
				if pos < 0 {
					pos = len(args)
				}
				args = append(args[:pos], append(extra, args[pos:]...)...)
			} else {
				args = append(args, extra...)
			}
		}

		appendLog("starting ffmpeg; target video bitrate=%dkbps; args: %v", currentVideoKbps, args)

		ctx, cancel := context.WithCancel(context.Background())
		ctxCancel = cancel
		cmd := exec.CommandContext(ctx, "ffmpeg", args...)
		stdout, _ := cmd.StdoutPipe()
		stderr, _ := cmd.StderrPipe()

		if err := cmd.Start(); err != nil {
			appendLog("ffmpeg start error: %v", err)
			return c.Status(500).SendString("failed to start ffmpeg: " + err.Error())
		}

		ffmpegCmd = cmd
		startedAt = time.Now()

		go streamLogger(stdout, "stdout")
		go streamLogger(stderr, "stderr")
		go watchFFmpegExit(cmd)
		go bitrateScalerLoop()

		return c.JSON(fiber.Map{
			"message":          "stream started",
			"initialVideoKbps": currentVideoKbps,
		})
	})

	app.Post("/stop", func(c *fiber.Ctx) error {
		ffmpegMutex.Lock()
		defer ffmpegMutex.Unlock()
		if ffmpegCmd == nil {
			return c.SendString("no stream running")
		}
		appendLog("stopping ffmpeg (cancel)")
		if ctxCancel != nil {
			ctxCancel()
		}
		done := make(chan struct{})
		go func() {
			ffmpegCmd.Process.Wait()
			close(done)
		}()
		select {
		case <-done:
			appendLog("ffmpeg exited after cancel")
		case <-time.After(6 * time.Second):
			appendLog("forcing kill of ffmpeg")
			_ = ffmpegCmd.Process.Kill()
		}
		ffmpegCmd = nil
		return c.SendString("stream stopped")
	})

	app.Get("/logs", func(c *fiber.Ctx) error {
		return c.SendString(logBuf.String())
	})

	app.Get("/status", func(c *fiber.Ctx) error {
		ffmpegMutex.Lock()
		running := ffmpegCmd != nil
		ffmpegMutex.Unlock()
		uptime := ""
		if !startedAt.IsZero() && running {
			uptime = time.Since(startedAt).String()
		}
		return c.JSON(fiber.Map{
			"running":          running,
			"uptime":           uptime,
			"videoKbps":        currentVideoKbps,
			"lastMeasuredMbps": lastMeasuredMbps,
			"lastReportAt":     lastReportAt,
		})
	})

	app.Post("/speedtest", func(c *fiber.Ctx) error {
		start := time.Now()
		var total int64
		rc := c.Context().RequestBodyStream()
		if rc == nil {
			b := c.Body()
			total = int64(len(b))
		} else {
			buf := make([]byte, 32*1024)
			for {
				n, err := rc.Read(buf)
				if n > 0 {
					total += int64(n)
				}
				if err != nil {
					if err == io.EOF {
						break
					}
					appendLog("speedtest read error: %v", err)
					break
				}
			}
		}
		secs := time.Since(start).Seconds()
		mbps := 0.0
		if secs > 0 {
			mbps = (float64(total) * 8.0) / secs / 1e6
		}
		appendLog("speedtest: %d bytes in %v => %.3f Mbps", total, time.Since(start), mbps)
		return c.JSON(fiber.Map{
			"bytes": total,
			"secs":  secs,
			"mbps":  mbps,
		})
	})

	app.Post("/report_speed", func(c *fiber.Ctx) error {
		type payload struct {
			Mbps float64 `json:"mbps"`
		}
		var p payload
		if err := c.BodyParser(&p); err != nil {
			return c.Status(400).SendString("invalid: " + err.Error())
		}
		if p.Mbps <= 0 {
			return c.Status(400).SendString("invalid mbps")
		}
		lastMeasuredMbps = p.Mbps
		lastReportAt = time.Now()
		appendLog("received speed report: %.3f Mbps", p.Mbps)
		return c.SendStatus(200)
	})

	port := os.Getenv("PORT")
	if port == "" {
		port = DefaultPort
	}
	appendLog("server listening on :%s", port)
	log.Fatal(app.Listen(":" + port))
}

func computeVideoKbps(measuredMbps float64) int {
	if measuredMbps <= 0 {
		measuredMbps = 4.0
	}
	k := int(measuredMbps*1000*SafeFraction) - AudioReserveKbps
	if k < MinVideoKbps {
		k = MinVideoKbps
	}
	if k > MaxVideoKbps {
		k = MaxVideoKbps
	}
	return k
}

func bitrateScalerLoop() {
	ticker := time.NewTicker(ScaleCheckInterval)
	defer ticker.Stop()
	for range ticker.C {
		ffmpegMutex.Lock()
		running := ffmpegCmd != nil
		ffmpegMutex.Unlock()
		if !running {
			return
		}
		if time.Since(lastReportAt) > SpeedReportTimeout {
			appendLog("no recent speed reports (last at %v), skipping auto-scale", lastReportAt)
			continue
		}
		measured := lastMeasuredMbps
		targetKbps := computeVideoKbps(measured)
		if targetKbps < currentVideoKbps {
			recentDrops++
			appendLog("detected lower recommended bitrate (%dk < current %dk), drops=%d", targetKbps, currentVideoKbps, recentDrops)
			if recentDrops >= DropConsecutive {
				appendLog("applying lowered bitrate -> restarting ffmpeg with %dk", targetKbps)
				if err := restartFFmpegWithNewKbps(targetKbps); err != nil {
					appendLog("failed to restart ffmpeg: %v", err)
				} else {
					currentVideoKbps = targetKbps
					recentDrops = 0
				}
			}
		} else if targetKbps > currentVideoKbps+500 {
			appendLog("network improved (recommend %dk > current %dk), raising bitrate", targetKbps, currentVideoKbps)
			if err := restartFFmpegWithNewKbps(targetKbps); err != nil {
				appendLog("failed to raise bitrate: %v", err)
			} else {
				currentVideoKbps = targetKbps
				recentDrops = 0
			}
		} else {
			recentDrops = 0
		}
	}
}

func restartFFmpegWithNewKbps(newKbps int) error {
	ffmpegMutex.Lock()
	if ffmpegCmd == nil {
		ffmpegMutex.Unlock()
		return fmt.Errorf("no ffmpeg running")
	}
	if ctxCancel != nil {
		ctxCancel()
	}
	done := make(chan struct{})
	go func() {
		ffmpegCmd.Process.Wait()
		close(done)
	}()
	select {
	case <-done:
		appendLog("previous ffmpeg exited before restart")
	case <-time.After(5 * time.Second):
		appendLog("forcing kill for restart")
		_ = ffmpegCmd.Process.Kill()
	}
	ffmpegCmd = nil
	ffmpegMutex.Unlock()

	inp := os.Getenv("YT_LAST_INPUT")
	key := os.Getenv("YT_LAST_KEY")
	orientation := os.Getenv("YT_LAST_ORIENT")
	extraArgs := os.Getenv("YT_LAST_EXTRA")

	if inp == "" || key == "" {
		appendLog("missing YT_LAST_INPUT or YT_LAST_KEY env vars; cannot auto-restart")
		return fmt.Errorf("missing last-start environment")
	}

	rtmpUrl := fmt.Sprintf("rtmp://a.rtmp.youtube.com/live2/%s", key)
	args := []string{"-re", "-stream_loop", "-1", "-i", inp}
	if orientation == "transpose1" {
		args = append(args, "-vf", "transpose=1")
	} else if orientation == "transpose2" {
		args = append(args, "-vf", "transpose=2")
	}
	gop := strconv.Itoa(DefaultFPS * KeyframeIntervalSec)
	videoBitrateArg := fmt.Sprintf("%dk", newKbps)

	args = append(args,
		"-r", strconv.Itoa(DefaultFPS),
		"-g", gop,
		"-c:v", "libx264",
		"-preset", "veryfast",
		"-tune", "zerolatency",
		"-b:v", videoBitrateArg,
		"-minrate", videoBitrateArg,
		"-maxrate", videoBitrateArg,
		"-bufsize", strconv.Itoa(newKbps*2)+"k",
		"-c:a", "aac",
		"-b:a", "128k",
		"-pix_fmt", "yuv420p",
		"-f", "flv", rtmpUrl,
	)
	if extraArgs != "" {
		args = append(args[:len(args)-2], append(splitArgs(extraArgs), args[len(args)-2:]...)...)
	}

	appendLog("restarting ffmpeg with new bitrate %dk; args: %v", newKbps, args)

	ctx, cancel := context.WithCancel(context.Background())
	ctxCancel = cancel
	cmd := exec.CommandContext(ctx, "ffmpeg", args...)
	stdout, _ := cmd.StdoutPipe()
	stderr, _ := cmd.StderrPipe()

	if err := cmd.Start(); err != nil {
		appendLog("failed to start new ffmpeg: %v", err)
		return err
	}

	ffmpegMutex.Lock()
	ffmpegCmd = cmd
	ffmpegMutex.Unlock()

	go streamLogger(stdout, "stdout")
	go streamLogger(stderr, "stderr")
	go watchFFmpegExit(cmd)

	return nil
}

func streamLogger(pipe io.ReadCloser, label string) {
	scanner := bufio.NewScanner(pipe)
	for scanner.Scan() {
		appendLog("ffmpeg %s: %s", label, scanner.Text())
	}
}

func watchFFmpegExit(cmd *exec.Cmd) {
	err := cmd.Wait()
	ffmpegMutex.Lock()
	defer ffmpegMutex.Unlock()
	if err != nil {
		appendLog("ffmpeg exited with error: %v", err)
	} else {
		appendLog("ffmpeg exited gracefully")
	}
	ffmpegCmd = nil
	if ctxCancel != nil {
		ctxCancel()
		ctxCancel = nil
	}
}

func splitArgs(s string) []string {
	out := []string{}
	if s == "" {
		return out
	}
	cur := ""
	inQuotes := false
	for _, r := range s {
		switch r {
		case ' ':
			if inQuotes {
				cur += string(r)
			} else {
				if cur != "" {
					out = append(out, cur)
					cur = ""
				}
			}
		case '"':
			inQuotes = !inQuotes
		default:
			cur += string(r)
		}
	}
	if cur != "" {
		out = append(out, cur)
	}
	return out
}
