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
	"sync"
	"time"

	"github.com/gofiber/fiber/v2"
)

const (
	DefaultPort         = "3000"
	VideoBitrateKbps    = 3000  // fixed 1080p60 target
	AudioBitrateKbps    = 128
	FPS                 = 60
	KeyframeIntervalSec = 2
)

var (
	ffmpegMutex sync.Mutex
	ffmpegCmd   *exec.Cmd
	ctxCancel   context.CancelFunc
	logBuf      bytes.Buffer
	startedAt   time.Time
)

func appendLog(format string, a ...interface{}) {
	msg := fmt.Sprintf(format, a...)
	log.Println(msg)
	logBuf.WriteString(time.Now().Format("15:04:05 ") + msg + "\n")
	if logBuf.Len() > 300000 {
		b := logBuf.Bytes()
		logBuf.Reset()
		logBuf.Write(b[len(b)/2:])
	}
}

type startRequest struct {
	StreamKey   string `json:"streamKey"`
	VideoURL    string `json:"videoUrl"`
	Orientation string `json:"orientation"`
	ExtraArgs   string `json:"extraArgs"`
}

func main() {
	app := fiber.New()
	publicDir := filepath.Join(".", "public")
	app.Static("/", publicDir)

	app.Post("/start", func(c *fiber.Ctx) error {
		var req startRequest
		if err := c.BodyParser(&req); err != nil {
			return c.Status(400).SendString("invalid request")
		}
		if req.StreamKey == "" || req.VideoURL == "" {
			return c.Status(400).SendString("streamKey and videoUrl required")
		}

		ffmpegMutex.Lock()
		defer ffmpegMutex.Unlock()
		if ffmpegCmd != nil {
			return c.SendString("stream already running")
		}

		rtmpURL := fmt.Sprintf("rtmp://a.rtmp.youtube.com/live2/%s", req.StreamKey)
		gop := FPS * KeyframeIntervalSec
		videoRate := fmt.Sprintf("%dk", VideoBitrateKbps)
		audioRate := fmt.Sprintf("%dk", AudioBitrateKbps)

		args := []string{
			"-re", "-i", req.VideoURL,
			"-r", fmt.Sprint(FPS),
			"-g", fmt.Sprint(gop),
			"-c:v", "libx264",
			"-preset", "ultrafast",
			"-tune", "zerolatency",
			"-pix_fmt", "yuv420p",
			"-b:v", videoRate,
			"-minrate", videoRate,
			"-maxrate", videoRate,
			"-bufsize", fmt.Sprintf("%dk", VideoBitrateKbps*2),
			"-threads", "4",
			"-c:a", "aac",
			"-b:a", audioRate,
			"-f", "flv", rtmpURL,
		}

		if req.Orientation == "transpose1" {
			args = append([]string{"-vf", "transpose=1"}, args...)
		} else if req.Orientation == "transpose2" {
			args = append([]string{"-vf", "transpose=2"}, args...)
		}

		if req.ExtraArgs != "" {
			args = append(args, splitArgs(req.ExtraArgs)...)
		}

		appendLog("Starting ffmpeg constant stream 1080p60 @ %dkbps", VideoBitrateKbps)
		ctx, cancel := context.WithCancel(context.Background())
		ctxCancel = cancel
		cmd := exec.CommandContext(ctx, "ffmpeg", args...)
		stdout, _ := cmd.StdoutPipe()
		stderr, _ := cmd.StderrPipe()

		if err := cmd.Start(); err != nil {
			appendLog("ffmpeg error: %v", err)
			return c.Status(500).SendString("ffmpeg start failed")
		}

		ffmpegCmd = cmd
		startedAt = time.Now()

		go streamLog(stdout, "stdout")
		go streamLog(stderr, "stderr")
		go watchExit(cmd)

		return c.JSON(fiber.Map{"message": "stream started"})
	})

	app.Post("/stop", func(c *fiber.Ctx) error {
		ffmpegMutex.Lock()
		defer ffmpegMutex.Unlock()
		if ffmpegCmd == nil {
			return c.SendString("no stream running")
		}
		appendLog("stopping ffmpeg")
		if ctxCancel != nil {
			ctxCancel()
		}
		_ = ffmpegCmd.Process.Kill()
		ffmpegCmd = nil
		return c.SendString("stream stopped")
	})

	app.Get("/status", func(c *fiber.Ctx) error {
		ffmpegMutex.Lock()
		running := ffmpegCmd != nil
		ffmpegMutex.Unlock()
		uptime := ""
		if running {
			uptime = time.Since(startedAt).String()
		}
		return c.JSON(fiber.Map{"running": running, "uptime": uptime})
	})

	app.Get("/logs", func(c *fiber.Ctx) error {
		return c.SendString(logBuf.String())
	})

	port := os.Getenv("PORT")
	if port == "" {
		port = DefaultPort
	}
	appendLog("Server running on port %s", port)
	log.Fatal(app.Listen(":" + port))
}

func streamLog(pipe io.ReadCloser, label string) {
	sc := bufio.NewScanner(pipe)
	for sc.Scan() {
		appendLog("[%s] %s", label, sc.Text())
	}
}

func watchExit(cmd *exec.Cmd) {
	err := cmd.Wait()
	ffmpegMutex.Lock()
	defer ffmpegMutex.Unlock()
	if err != nil {
		appendLog("ffmpeg crashed: %v", err)
	} else {
		appendLog("ffmpeg exited cleanly")
	}
	ffmpegCmd = nil
	if ctxCancel != nil {
		ctxCancel()
		ctxCancel = nil
	}
}

func splitArgs(s string) []string {
	out := []string{}
	cur := ""
	inQuotes := false
	for _, r := range s {
		switch r {
		case ' ':
			if inQuotes {
				cur += string(r)
			} else if cur != "" {
				out = append(out, cur)
				cur = ""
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
