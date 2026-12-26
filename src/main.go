package main

import (
"bufio"
"bytes"
"context"
"encoding/binary"
"encoding/json"
"fmt"
"io"
"log"
"math"
"math/rand"
"net"
"net/http"
"os"
"os/exec"
"path/filepath"
"runtime/debug"
"strings"
"time"
)

type Config struct {
WindowsIP       string `json:"windows_ip"`
AudioSocketPort int    `json:"audiosocket_port"`
FreePBXIP       string `json:"freepbx_ip"`
OwnerExtension  string `json:"owner_extension"`
JellyfinURL     string `json:"jellyfin_url"`
JellyfinAPIKey  string `json:"jellyfin_api_key"`
ModelPath       string `json:"model_path"`
PiperExe        string `json:"piper_exe"`
PiperVoice      string `json:"piper_voice"`
}

type Msg struct {
Role    string `json:"role"`
Content string `json:"content"`
}

var cfg Config
var typingPCM []byte
var fallbackHoldPCM []byte
var whisperExe string
var whisperModel string

func main() {
f, _ := os.OpenFile("finny-runtime.log", os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
log.SetOutput(io.MultiWriter(os.Stdout, f))

data, err := os.ReadFile("config.json")
if err != nil {
log.Fatalf("config.json error: %v", err)
}
json.Unmarshal(data, &cfg)

filepath.Walk("whisper", func(path string, info os.FileInfo, err error) error {
if err == nil && strings.EqualFold(info.Name(), "whisper-cli.exe") {
whisperExe = path
}
return nil
})
whisperModel = filepath.Join("whisper", "ggml-base.en.bin")
log.Printf("Whisper STT: %s | Model: %s", whisperExe, whisperModel)

typingPCM = generateKeyboardPCM(12)
fallbackHoldPCM = generateHoldChordPCM(20)

serverExe := filepath.Join("engine", "llama-server.exe")
if _, err := os.Stat(serverExe); err == nil {
cmd := exec.Command(serverExe, "-m", cfg.ModelPath, "--host", "127.0.0.1", "--port", "8081", "-c", "2048")
if err := cmd.Start(); err == nil {
log.Println("Started persistent llama-server on 127.0.0.1:8081")
}
}

ln, err := net.Listen("tcp", fmt.Sprintf("0.0.0.0:%d", cfg.AudioSocketPort))
if err != nil {
log.Fatalf("Listen error: %v", err)
}
log.Printf("Finny ready on :%d (Auto-reset on hangup enabled)", cfg.AudioSocketPort)

for {
conn, err := ln.Accept()
if err == nil {
go handleCall(conn)
}
}
}

func handleCall(conn net.Conn) {
ctx, cancel := context.WithCancel(context.Background())
defer func() {
cancel()
conn.Close()
debug.FreeOSMemory()
log.Println("==> Caller hung up - chat memory wiped & RAM freed.")
}()

log.Println("==> New call connected! Starting fresh chat session.")

messages := []Msg{
{
Role:    "system",
Content: "You are Finny, a friendly, natural-sounding phone receptionist for Kahleel's personal Jellyfin server. Always start your reply by naturally repeating back or summarizing what the caller just said so they know you understood (for example: 'Got it, so you want to know if...' or 'Okay, you're having trouble with...'), then give a helpful 1-2 sentence spoken reply. If they want a human, representative, or Kahleel, include [TRANSFER]. If they ask if Jellyfin is online, down, or having issues, include [CHECK_SERVER].",
},
}

audioCh := make(chan []byte, 64)
go func() {
defer cancel()
hdr := make([]byte, 3)
payload := make([]byte, 4096)
for {
if _, err := io.ReadFull(conn, hdr); err != nil {
return
}
msgType := hdr[0]
plen := binary.BigEndian.Uint16(hdr[1:3])
if int(plen) > len(payload) {
payload = make([]byte, plen)
}
if _, err := io.ReadFull(conn, payload[:plen]); err != nil {
return
}
if msgType == 0x00 {
return
}
if msgType == 0x10 && plen >= 320 {
chunk := make([]byte, plen)
copy(chunk, payload[:plen])
select {
case audioCh <- chunk:
default:
}
}
}
}()

speak(ctx, conn, "Hey there! Thanks for calling Jellyfin support, this is Finny. How can I help you today?")

var speechBuf bytes.Buffer
silenceFrames := 0
speaking := false

for {
select {
case <-ctx.Done():
return
case chunk := <-audioCh:
if frameEnergy(chunk) > 550 {
speaking = true
silenceFrames = 0
speechBuf.Write(chunk)
} else if speaking {
speechBuf.Write(chunk)
silenceFrames++
if silenceFrames > 42 {
speaking = false
silenceFrames = 0
audio := append([]byte(nil), speechBuf.Bytes()...)
speechBuf.Reset()

userText := transcribeWhisper(audio)
if ctx.Err() != nil {
return
}
if userText == "" {
speak(ctx, conn, "Sorry, I didn't quite catch that - could you say that one more time?")
continue
}

messages = append(messages, Msg{Role: "user", Content: userText})
respCh := make(chan string, 1)
go func(hist []Msg) { respCh <- askWarmLLM(hist) }(append([]Msg(nil), messages...))

reply := streamTypingUntilReady(ctx, conn, respCh)
if ctx.Err() != nil {
return
}
messages = append(messages, Msg{Role: "assistant", Content: reply})

if strings.Contains(reply, "[CHECK_SERVER]") {
clean := strings.TrimSpace(strings.ReplaceAll(reply, "[CHECK_SERVER]", ""))
if clean != "" {
speak(ctx, conn, clean)
}
speak(ctx, conn, "Let me put you on a quick hold while I check the Jellyfin server.")
playHoldMusic(ctx, conn, 3*time.Second)
speak(ctx, conn, checkJellyfinHealth())
} else if strings.Contains(reply, "[TRANSFER]") {
speak(ctx, conn, "No problem at all - I'm placing you on hold while I reach Kahleel for you.")
playHoldMusic(ctx, conn, 3*time.Second)
if ctx.Err() == nil {
triggerTransfer(userText)
}
return
} else {
speak(ctx, conn, reply)
}
}
}
}
}
}
func transcribeWhisper(pcm []byte) string {
wavPath := filepath.Join(os.TempDir(), fmt.Sprintf("finny_in_%d.wav", time.Now().UnixNano()))
defer os.Remove(wavPath)
writeWav16k(wavPath, pcm)

if whisperExe == "" {
log.Println("whisper-cli.exe not found")
return ""
}
cmd := exec.Command(whisperExe, "-m", whisperModel, "-f", wavPath, "--no-timestamps", "-nt")
out, err := cmd.CombinedOutput()
if err != nil {
log.Printf("Whisper error: %v | %s", err, string(out))
return ""
}

var clean []string
for _, l := range strings.Split(string(out), "\n") {
t := strings.TrimSpace(l)
if t != "" && !strings.HasPrefix(t, "[") && !strings.HasPrefix(t, "(") {
clean = append(clean, t)
}
}
txt := strings.Join(clean, " ")
log.Printf("Whisper heard: %q", txt)
return txt
}

func speak(ctx context.Context, conn net.Conn, text string) {
if ctx.Err() != nil {
return
}
mp3Path := filepath.Join(os.TempDir(), fmt.Sprintf("finny_out_%d.mp3", time.Now().UnixNano()))
rawPath := filepath.Join(os.TempDir(), fmt.Sprintf("finny_out_%d.raw", time.Now().UnixNano()))
defer os.Remove(mp3Path)
defer os.Remove(rawPath)

uvxPath := filepath.Join("tools", "uvx.exe")
ffPath := filepath.Join("tools", "ffmpeg.exe")

ttsCmd := exec.CommandContext(ctx, uvxPath, "--from", "edge-tts", "edge-tts", "--voice", "en-US-EmmaMultilingualNeural", "--rate=+4%", "--text", text, "--write-media", mp3Path)
if out, err := ttsCmd.CombinedOutput(); err == nil {
ffCmd := exec.CommandContext(ctx, ffPath, "-y", "-i", mp3Path, "-af", "highpass=f=200,lowpass=f=3400,aresample=8000:resampler=soxr", "-ac", "1", "-f", "s16le", rawPath)
if ffOut, err := ffCmd.CombinedOutput(); err == nil {
if pcm8k, err := os.ReadFile(rawPath); err == nil && len(pcm8k) >= 320 {
streamPCM8k(ctx, conn, pcm8k)
return
}
} else {
log.Printf("FFmpeg error: %v | %s", err, string(ffOut))
}
} else {
log.Printf("edge-tts error: %v | %s", err, string(out))
}

if ctx.Err() != nil {
return
}
cmd := exec.CommandContext(ctx, cfg.PiperExe, "--model", cfg.PiperVoice, "--output_raw")
cmd.Stdin = strings.NewReader(text)
var out bytes.Buffer
cmd.Stdout = &out
if err := cmd.Run(); err != nil {
return
}
raw22k := out.Bytes()
inSamples := len(raw22k) / 2
ratio := 22050.0 / 8000.0
outSamples := int(float64(inSamples) / ratio)
pcm8k := make([]byte, outSamples*2)
for i := 0; i < outSamples; i++ {
idx := int(float64(i) * ratio)
if idx < inSamples {
copy(pcm8k[i*2:i*2+2], raw22k[idx*2:idx*2+2])
}
}
streamPCM8k(ctx, conn, pcm8k)
}

func streamPCM8k(ctx context.Context, conn net.Conn, pcm8k []byte) {
ticker := time.NewTicker(20 * time.Millisecond)
defer ticker.Stop()
for i := 0; i+320 <= len(pcm8k); i += 320 {
select {
case <-ctx.Done():
return
case <-ticker.C:
if !sendAudioFrame(conn, pcm8k[i:i+320]) {
return
}
}
}
}

func askWarmLLM(messages []Msg) string {
reqBody, _ := json.Marshal(map[string]interface{}{
"messages":     messages,
"max_tokens":   85,
"temperature":  0.4,
"cache_prompt": false,
})
client := &http.Client{Timeout: 12 * time.Second}
llmURL := "http://" + "127.0.0.1:8081/v1/chat/completions"
resp, err := client.Post(llmURL, "application/json", bytes.NewReader(reqBody))
if err != nil {
return "Got it, let me check on that for you right away."
}
defer resp.Body.Close()

var parsed struct {
Choices []struct {
Message struct {
Content string `json:"content"`
} `json:"message"`
} `json:"choices"`
}
if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil || len(parsed.Choices) == 0 {
return "Sure thing, let me help you with that."
}
ans := strings.TrimSpace(parsed.Choices[0].Message.Content)
log.Printf("Finny reply: %s", ans)
return ans
}

func streamTypingUntilReady(ctx context.Context, conn net.Conn, respCh <-chan string) string {
ticker := time.NewTicker(20 * time.Millisecond)
defer ticker.Stop()
offset := 0
for {
select {
case <-ctx.Done():
return ""
case ans := <-respCh:
return ans
case <-ticker.C:
if offset+320 > len(typingPCM) {
offset = 0
}
sendAudioFrame(conn, typingPCM[offset:offset+320])
offset += 320
}
}
}

func playHoldMusic(ctx context.Context, conn net.Conn, duration time.Duration) {
pcm := fallbackHoldPCM
if custom, err := os.ReadFile("hold.raw"); err == nil && len(custom) > 3200 {
pcm = custom
}
ticker := time.NewTicker(20 * time.Millisecond)
defer ticker.Stop()
end := time.Now().Add(duration)
offset := 0
for time.Now().Before(end) {
select {
case <-ctx.Done():
return
case <-ticker.C:
if offset+320 > len(pcm) {
offset = 0
}
if !sendAudioFrame(conn, pcm[offset:offset+320]) {
return
}
offset += 320
}
}
}

func sendAudioFrame(conn net.Conn, chunk []byte) bool {
frame := make([]byte, 323)
frame[0] = 0x10
binary.BigEndian.PutUint16(frame[1:3], 320)
copy(frame[3:], chunk)
_, err := conn.Write(frame)
return err == nil
}

func generateKeyboardPCM(seconds int) []byte {
totalSamples := 8000 * seconds
buf := make([]byte, totalSamples*2)
r := rand.New(rand.NewSource(42))
pos := 400
for pos < totalSamples-200 {
for i := 0; i < 140 && pos+i < totalSamples; i++ {
env := math.Exp(-float64(i) / 28.0)
noise := (r.Float64()*2 - 1) * 1400 * env
thock := math.Sin(2*math.Pi*320*float64(i)/8000.0) * 900 * env
binary.LittleEndian.PutUint16(buf[(pos+i)*2:(pos+i)*2+2], uint16(int16(noise+thock)))
}
pos += 720 + r.Intn(960)
}
return buf
}

func generateHoldChordPCM(seconds int) []byte {
totalSamples := 8000 * seconds
buf := make([]byte, totalSamples*2)
chords := [][]float64{
{261.63, 329.63, 392.00, 493.88},
{220.00, 261.63, 329.63, 392.00},
{174.61, 220.00, 261.63, 349.23},
{196.00, 246.94, 293.66, 392.00},
}
for i := 0; i < totalSamples; i++ {
t := float64(i) / 8000.0
chord := chords[int(t/2.5)%len(chords)]
beatEnv := 0.6 + 0.4*math.Sin(2*math.Pi*0.4*t)
var mix float64
for _, freq := range chord {
mix += math.Sin(2 * math.Pi * freq * t)
}
binary.LittleEndian.PutUint16(buf[i*2:i*2+2], uint16(int16((mix/float64(len(chord)))*1600*beatEnv)))
}
return buf
}

func triggerTransfer(summary string) {
c, err := net.DialTimeout("tcp", cfg.FreePBXIP+":5038", 3*time.Second)
if err != nil {
return
}
defer c.Close()
r := bufio.NewReader(c)
r.ReadString('\n')
fmt.Fprintf(c, "Action: Login\r\nUsername: finny\r\nSecret: finnyami123\r\n\r\n")
time.Sleep(150 * time.Millisecond)
fmt.Fprintf(c, "Action: Redirect\r\nChannel: AudioSocket\r\nExten: %s\r\nContext: from-internal\r\nPriority: 1\r\n\r\n", cfg.OwnerExtension)
time.Sleep(150 * time.Millisecond)
log.Printf("Transferred to %s (%s)", cfg.OwnerExtension, summary)
}

func frameEnergy(pcm []byte) int64 {
var sum int64
for i := 0; i+1 < len(pcm); i += 2 {
s := int16(binary.LittleEndian.Uint16(pcm[i : i+2]))
if s < 0 {
s = -s
}
sum += int64(s)
}
return sum / int64(len(pcm)/2)
}

func writeWav16k(path string, pcm []byte) {
f, err := os.Create(path)
if err != nil {
return
}
defer f.Close()

inSamples := len(pcm) / 2
up := make([]byte, inSamples*4)
for i := 0; i < inSamples; i++ {
s0 := int16(binary.LittleEndian.Uint16(pcm[i*2 : i*2+2]))
s1 := s0
if i+1 < inSamples {
s1 = int16(binary.LittleEndian.Uint16(pcm[(i+1)*2 : (i+1)*2+2]))
}
mid := int16((int32(s0) + int32(s1)) / 2)
binary.LittleEndian.PutUint16(up[i*4:i*4+2], uint16(s0))
binary.LittleEndian.PutUint16(up[i*4+2:i*4+4], uint16(mid))
}
upLen := uint32(len(up))

f.WriteString("RIFF")
binary.Write(f, binary.LittleEndian, uint32(36+upLen))
f.WriteString("WAVEfmt ")
binary.Write(f, binary.LittleEndian, uint32(16))
binary.Write(f, binary.LittleEndian, uint16(1))
binary.Write(f, binary.LittleEndian, uint16(1))
binary.Write(f, binary.LittleEndian, uint32(16000))
binary.Write(f, binary.LittleEndian, uint32(32000))
binary.Write(f, binary.LittleEndian, uint16(2))
binary.Write(f, binary.LittleEndian, uint16(16))
f.WriteString("data")
binary.Write(f, binary.LittleEndian, upLen)
f.Write(up)
}

func checkJellyfinHealth() string {
req, _ := http.NewRequest("GET", cfg.JellyfinURL+"/System/Info", nil)
req.Header.Set("X-Emby-Token", cfg.JellyfinAPIKey)
resp, err := http.DefaultClient.Do(req)
if err != nil || resp.StatusCode != 200 {
return "Thanks for holding! I checked Jellyfin, and it looks like the server is offline right now."
}
return "Thanks for holding! I just checked Jellyfin, and the server is online and running smoothly."
}
