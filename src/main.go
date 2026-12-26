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
"syscall"
"time"
)

type Config struct {
WindowsIP       string `json:"windows_ip"`
AudioSocketPort int    `json:"audiosocket_port"`
FreePBXIP       string `json:"freepbx_ip"`
OwnerExtension  string `json:"owner_extension"`
TransferNumber  string `json:"transfer_number"`
JellyfinURL     string `json:"jellyfin_url"`
JellyfinAPIKey  string `json:"jellyfin_api_key"`
ModelPath       string `json:"model_path"`
}

type Msg struct {
Role    string `json:"role"`
Content string `json:"content"`
}

var cfg Config
var typingPCM []byte
var fallbackHoldPCM []byte

func main() {
winmm := syscall.NewLazyDLL("winmm.dll")
winmm.NewProc("timeBeginPeriod").Call(1)

f, _ := os.OpenFile("finny-runtime.log", os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
log.SetOutput(io.MultiWriter(os.Stdout, f))

data, err := os.ReadFile("config.json")
if err != nil {
log.Fatalf("config.json error: %v", err)
}
json.Unmarshal(data, &cfg)

typingPCM = generateKeyboardPCM(12)
fallbackHoldPCM = generateHoldChordPCM(20)

serverExe := filepath.Join("engine", "llama-server.exe")
if _, err := os.Stat(serverExe); err == nil {
cmd := exec.Command(serverExe, "-m", cfg.ModelPath, "--host", "127.0.0.1", "--port", "8081", "-c", "1024", "-t", "2")
if err := cmd.Start(); err == nil {
log.Println("Started fast 4-thread llama-server on 127.0.0.1:8081")
}
}

pyExe := filepath.Join("tools", "venv", "Scripts", "python.exe")
if _, err := os.Stat(pyExe); err != nil {
pyExe = filepath.Join("tools", "uvx.exe")
}

var audioCmd *exec.Cmd
if strings.HasSuffix(pyExe, "python.exe") {
audioCmd = exec.Command(pyExe, filepath.Join("tools", "audio_server.py"))
} else {
audioCmd = exec.Command(pyExe, "--from", "faster-whisper", "--with", "edge-tts", "python", filepath.Join("tools", "audio_server.py"))
}
audioCmd.Stdout = f
audioCmd.Stderr = f
if err := audioCmd.Start(); err == nil {
log.Println("Started Audio Server (Whisper small.en + Emma) on 127.0.0.1:8085")
}

var mcpCmd *exec.Cmd
if strings.HasSuffix(pyExe, "python.exe") {
mcpCmd = exec.Command(pyExe, filepath.Join("tools", "jellyfin_mcp.py"))
} else {
mcpCmd = exec.Command(pyExe, "python", filepath.Join("tools", "jellyfin_mcp.py"))
}
mcpCmd.Stdout = f
mcpCmd.Stderr = f
if err := mcpCmd.Start(); err == nil {
log.Println("Started Jellyfin MCP Server on 127.0.0.1:8086")
}

ln, err := net.Listen("tcp", fmt.Sprintf("0.0.0.0:%d", cfg.AudioSocketPort))
if err != nil {
log.Fatalf("Listen error: %v", err)
}
log.Printf("Finny fully wired on :%d (MCP + Few-shot trained + 1ms timer + Self-Heal Watchdog)", cfg.AudioSocketPort)
go runSelfHealWatchdog()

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
Content: "You are Finny, Kahleel's sharp, casual phone receptionist for his Jellyfin media server. Rules: 1) Reply in ONE short spoken sentence under 12 words. 2) Echo what the caller asked in 3-4 words, then answer or trigger a tag. 3) Available tags: [MCP:get_server_status], [MCP:search_library|TITLE], [MCP:get_recent_items], [MCP:get_active_streams], [MCP:scan_library], [TRANSFER]. Never explain tags.",
},
{Role: "user", Content: "Is Jellyfin working right now?"},
{Role: "assistant", Content: "Checking Jellyfin status now. [MCP:get_server_status]"},
{Role: "user", Content: "Do you have the movie Interstellar?"},
{Role: "assistant", Content: "Searching for Interstellar now. [MCP:search_library|Interstellar]"},
{Role: "user", Content: "What new movies or shows were added recently?"},
{Role: "assistant", Content: "Checking recent Jellyfin additions. [MCP:get_recent_items]"},
{Role: "user", Content: "Is anyone watching anything on the server right now?"},
{Role: "assistant", Content: "Checking active streams now. [MCP:get_active_streams]"},
{Role: "user", Content: "Can you refresh or scan the library?"},
{Role: "assistant", Content: "Starting a library scan now. [MCP:scan_library]"},
{Role: "user", Content: "Let me talk to Kahleel or a real person."},
{Role: "assistant", Content: "Connecting you to Kahleel now. [TRANSFER]"},
{Role: "user", Content: "My video keeps buffering on my TV."},
{Role: "assistant", Content: "Buffering on your TV - try lowering playback quality to 720p."},
}

audioCh := make(chan []byte, 128)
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

if g, err := os.ReadFile(filepath.Join("tools", "greeting.raw")); err == nil && len(g) >= 320 {
streamPCM8k(ctx, conn, g)
} else {
speak(ctx, conn, "Hey there! Thanks for calling Jellyfin support, this is Finny. How can I help?")
}

drainLoop:
for {
select {
case <-audioCh:
default:
break drainLoop
}
}

var preRoll [][]byte
var speechBuf bytes.Buffer
silenceFrames := 0
speaking := false

for {
select {
case <-ctx.Done():
return
case chunk := <-audioCh:
if frameEnergy(chunk) > 420 {
if !speaking {
speaking = true
for _, prev := range preRoll {
speechBuf.Write(prev)
}
preRoll = nil
}
silenceFrames = 0
speechBuf.Write(chunk)
} else if speaking {
speechBuf.Write(chunk)
silenceFrames++
if silenceFrames > 28 {
speaking = false
silenceFrames = 0
audio := append([]byte(nil), speechBuf.Bytes()...)
speechBuf.Reset()

userText := transcribeWhisper(audio)
if ctx.Err() != nil {
return
}
if userText == "" {
speak(ctx, conn, "Sorry, I missed that - say that again?")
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

if strings.Contains(reply, "[MCP:") {
toolName, toolArg := parseMCPTag(reply)
if chk, err := os.ReadFile(filepath.Join("tools", "checking.raw")); err == nil && len(chk) >= 320 {
streamPCM8k(ctx, conn, chk)
}
resCh := make(chan string, 1)
go func() { resCh <- callJellyfinMCP(toolName, toolArg) }()
playHoldMusic(ctx, conn, 500*time.Millisecond)
speak(ctx, conn, <-resCh)
} else if strings.Contains(reply, "[TRANSFER]") {
speak(ctx, conn, "Sure thing, putting you on hold while I reach Kahleel.")
playHoldMusic(ctx, conn, 2*time.Second)
if ctx.Err() == nil {
triggerTransfer(userText)
}
return
} else {
speak(ctx, conn, reply)
}
}
} else {
preRoll = append(preRoll, chunk)
if len(preRoll) > 15 {
preRoll = preRoll[1:]
}
}
}
}
}
func transcribeWhisper(pcm []byte) string {
client := &http.Client{Timeout: 45 * time.Second}
url := "http://" + "127.0.0.1:8085/stt"
resp, err := client.Post(url, "application/octet-stream", bytes.NewReader(pcm))
if err != nil {
log.Printf("STT HTTP error: %v", err)
return ""
}
defer resp.Body.Close()
b, _ := io.ReadAll(resp.Body)
txt := strings.TrimSpace(string(b))
log.Printf("Whisper heard: %q", txt)
return txt
}

func speak(ctx context.Context, conn net.Conn, text string) {
if ctx.Err() != nil || strings.TrimSpace(text) == "" {
return
}
client := &http.Client{Timeout: 45 * time.Second}
url := "http://" + "127.0.0.1:8085/tts"
req, _ := http.NewRequestWithContext(ctx, "POST", url, strings.NewReader(text))
resp, err := client.Do(req)
if err != nil {
log.Printf("TTS HTTP error: %v", err)
return
}
defer resp.Body.Close()
pcm8k, err := io.ReadAll(resp.Body)
if err == nil && len(pcm8k) >= 320 {
streamPCM8k(ctx, conn, pcm8k)
}
}

func streamPCM8k(ctx context.Context, conn net.Conn, pcm8k []byte) {
nextTick := time.Now()
for i := 0; i+320 <= len(pcm8k); i += 320 {
if ctx.Err() != nil {
return
}
if !sendAudioFrame(conn, pcm8k[i:i+320]) {
return
}
nextTick = nextTick.Add(20 * time.Millisecond)
if sleep := time.Until(nextTick) - 2*time.Millisecond; sleep > 0 {
time.Sleep(sleep)
}
for time.Now().Before(nextTick) {
}
}
}

func askWarmLLM(messages []Msg) string {
reqBody, _ := json.Marshal(map[string]interface{}{
"messages":     messages,
"max_tokens":   28,
"temperature":  0.3,
"cache_prompt": false,
})
client := &http.Client{Timeout: 45 * time.Second}
llmURL := "http://" + "127.0.0.1:8081/v1/chat/completions"
resp, err := client.Post(llmURL, "application/json", bytes.NewReader(reqBody))
if err != nil {
return "Got it, checking that now. [MCP:get_server_status]"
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
return "Sure thing, checking Jellyfin. [MCP:get_server_status]"
}
ans := strings.TrimSpace(parsed.Choices[0].Message.Content)
log.Printf("Finny reply: %s", ans)
return ans
}

func parseMCPTag(reply string) (string, string) {
s := strings.Index(reply, "[MCP:")
e := strings.Index(reply[s:], "]")
if s == -1 || e == -1 {
return "get_server_status", ""
}
inner := reply[s+5 : s+e]
parts := strings.SplitN(inner, "|", 2)
if len(parts) == 2 {
return strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
}
return strings.TrimSpace(parts[0]), ""
}

func callJellyfinMCP(toolName, queryArg string) string {
args := map[string]interface{}{}
if queryArg != "" {
args["query"] = queryArg
}
rpcReq, _ := json.Marshal(map[string]interface{}{
"jsonrpc": "2.0",
"id":      1,
"method":  "tools/call",
"params": map[string]interface{}{
"name":      toolName,
"arguments": args,
},
})
client := &http.Client{Timeout: 5 * time.Second}
mcpURL := "http://" + "127.0.0.1:8086/mcp"
resp, err := client.Post(mcpURL, "application/json", bytes.NewReader(rpcReq))
if err != nil {
return "Sorry, I couldn't reach the Jellyfin MCP server right now."
}
defer resp.Body.Close()

var rpcResp struct {
Result struct {
Content []struct {
Text string `json:"text"`
} `json:"content"`
} `json:"result"`
}
if err := json.NewDecoder(resp.Body).Decode(&rpcResp); err == nil && len(rpcResp.Result.Content) > 0 {
out := rpcResp.Result.Content[0].Text
log.Printf("MCP [%s] -> %s", toolName, out)
return out
}
return "Done checking Jellyfin."
}

func streamTypingUntilReady(ctx context.Context, conn net.Conn, respCh <-chan string) string {
nextTick := time.Now()
offset := 0
for {
select {
case <-ctx.Done():
return ""
case ans := <-respCh:
return ans
default:
if offset+320 > len(typingPCM) {
offset = 0
}
sendAudioFrame(conn, typingPCM[offset:offset+320])
offset += 320
nextTick = nextTick.Add(20 * time.Millisecond)
if sleep := time.Until(nextTick) - 2*time.Millisecond; sleep > 0 {
time.Sleep(sleep)
}
for time.Now().Before(nextTick) {
}
}
}
}

func playHoldMusic(ctx context.Context, conn net.Conn, duration time.Duration) {
pcm := fallbackHoldPCM
if custom, err := os.ReadFile("hold.raw"); err == nil && len(custom) > 3200 {
pcm = custom
}
nextTick := time.Now()
end := time.Now().Add(duration)
offset := 0
for time.Now().Before(end) {
if ctx.Err() != nil {
return
}
if offset+320 > len(pcm) {
offset = 0
}
if !sendAudioFrame(conn, pcm[offset:offset+320]) {
return
}
offset += 320
nextTick = nextTick.Add(20 * time.Millisecond)
if sleep := time.Until(nextTick) - 2*time.Millisecond; sleep > 0 {
time.Sleep(sleep)
}
for time.Now().Before(nextTick) {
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
target := cfg.TransferNumber
if target == "" {
target = "4075550199"
}
c, err := net.DialTimeout("tcp", cfg.FreePBXIP+":5038", 3*time.Second)
if err != nil {
log.Printf("AMI connect error: %v", err)
return
}
defer c.Close()

r := bufio.NewReader(c)
r.ReadString('\n')
fmt.Fprintf(c, "Action: Login\r\nUsername: finny\r\nSecret: finnyami123\r\n\r\n")
time.Sleep(100 * time.Millisecond)

fmt.Fprintf(c, "Action: CoreShowChannels\r\n\r\n")
c.SetReadDeadline(time.Now().Add(800 * time.Millisecond))
var activeChan string
for {
line, err := r.ReadString('\n')
if err != nil {
break
}
line = strings.TrimSpace(line)
if strings.HasPrefix(line, "Channel:") && !strings.Contains(line, "AudioSocket") {
activeChan = strings.TrimSpace(strings.TrimPrefix(line, "Channel:"))
}
if strings.Contains(line, "CoreShowChannelsComplete") {
break
}
}

if activeChan != "" {
log.Printf("Redirecting caller channel %s -> %s (Reason: %s)", activeChan, target, summary)
fmt.Fprintf(c, "Action: Redirect\r\nChannel: %s\r\nExten: %s\r\nContext: from-internal\r\nPriority: 1\r\n\r\n", activeChan, target)
time.Sleep(250 * time.Millisecond)
} else {
log.Printf("No active caller channel found to transfer to %s", target)
}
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
