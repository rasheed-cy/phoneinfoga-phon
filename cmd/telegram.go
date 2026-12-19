package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/spf13/cobra"
)

type telegramUpdate struct {
	UpdateID int64 `json:"update_id"`
	Message  *struct {
		Text string `json:"text"`
		Chat struct { ID int64 `json:"id"` } `json:"chat"`
		From struct { ID int64 `json:"id"` } `json:"from"`
	} `json:"message"`
}

type telegramUpdatesResponse struct {
	OK     bool             `json:"ok"`
	Result []telegramUpdate `json:"result"`
}

var telegramHTTP = &http.Client{Timeout: 45 * time.Second}
var veiledRateMu sync.Mutex
var veiledLastRequest = make(map[int64]time.Time)

func init() {
	rootCmd.AddCommand(&cobra.Command{
		Use:   "bot",
		Short: "Run the public Telegram bot",
		RunE:  runTelegramBot,
	})
}

func runTelegramBot(cmd *cobra.Command, args []string) error {
	token := strings.TrimSpace(os.Getenv("TELEGRAM_BOT_TOKEN"))
	if token == "" {
		return errors.New("TELEGRAM_BOT_TOKEN is required")
	}

	port := strings.TrimSpace(os.Getenv("PORT"))
	if port == "" { port = "8080" }
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"ok","service":"phoneinfoga-telegram"}`)
	})
	go func() {
		if err := http.ListenAndServe(":"+port, mux); err != nil {
			logrus.WithError(err).Error("Health server stopped")
		}
	}()

	logrus.Info("Telegram bot started; health endpoint is available at /health")
	return pollTelegram(context.Background(), token)
}

func pollTelegram(ctx context.Context, token string) error {
	offset := int64(0)
	for {
		updates, err := getTelegramUpdates(ctx, token, offset)
		if err != nil {
			logrus.WithError(err).Warn("Telegram polling failed; retrying")
			time.Sleep(3 * time.Second)
			continue
		}
		for _, update := range updates {
			offset = update.UpdateID + 1
			if update.Message == nil { continue }
			handleTelegramMessage(token, update.Message.Chat.ID, update.Message.Text)
		}
	}
}

func getTelegramUpdates(ctx context.Context, token string, offset int64) ([]telegramUpdate, error) {
	endpoint := fmt.Sprintf("https://api.telegram.org/bot%s/getUpdates?timeout=30&offset=%d", token, offset)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil { return nil, err }
	resp, err := telegramHTTP.Do(req)
	if err != nil { return nil, err }
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("Telegram returned HTTP %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	var result telegramUpdatesResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil { return nil, err }
	if !result.OK { return nil, errors.New("Telegram API rejected getUpdates") }
	return result.Result, nil
}

func sendTelegramMessage(token string, chatID int64, message string) error {
	payload, _ := json.Marshal(map[string]interface{}{"chat_id": chatID, "text": message})
	req, err := http.NewRequest(http.MethodPost,
		fmt.Sprintf("https://api.telegram.org/bot%s/sendMessage", token),
		bytes.NewReader(payload))
	if err != nil { return err }
	req.Header.Set("Content-Type", "application/json")
	resp, err := telegramHTTP.Do(req)
	if err != nil { return err }
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK { return fmt.Errorf("Telegram sendMessage returned HTTP %s", resp.Status) }
	return nil
}

func handleTelegramMessage(token string, chatID int64, text string) {
	text = strings.TrimSpace(text)
	switch {
	case text == "/start" || text == "/help":
		_ = sendTelegramMessage(token, chatID,
			"مرحباً بك في PhoneInfoga Bot\n\n"+
				"الأوامر المتاحة:\n/start - بدء الاستخدام\n/help - المساعدة\n"+
				"/scan +14155552671 - فحص PhoneInfoga\n"+
				"/veiled +967771296378 - تحليل Veiled Eye للبيانات التقنية العامة\n\n"+
				"استخدم الخدمة فقط للأرقام التي تملك حق فحصها.")
	case strings.HasPrefix(text, "/veiled"):
		parts := strings.Fields(text)
		if len(parts) != 2 {
			_ = sendTelegramMessage(token, chatID, "طريقة الاستخدام:\n/veiled +967771296378")
			return
		}
		number := parts[1]
		if len(number) < 8 || len(number) > 16 || !strings.HasPrefix(number, "+") {
			_ = sendTelegramMessage(token, chatID, "❌ أدخل الرقم بالصيغة الدولية، مثال: +967771296378")
			return
		}
		for _, digit := range number[1:] {
			if digit < '0' || digit > '9' {
				_ = sendTelegramMessage(token, chatID, "❌ استخدم + متبوعاً بأرقام فقط، دون مسافات أو رموز.")
				return
			}
		}
		if !allowVeiledRequest(chatID) {
			_ = sendTelegramMessage(token, chatID, "⏳ انتظر 20 ثانية قبل طلب فحص Veiled Eye آخر.")
			return
		}
		_ = sendTelegramMessage(token, chatID, "⏳ جارٍ تحليل البيانات التقنية العامة عبر Veiled Eye...")
		output, err := runVeiledEyeScan(number)
		if err != nil {
			_ = sendTelegramMessage(token, chatID, "تعذر تشغيل Veiled Eye. تحقق من سجل Render أو أعد المحاولة لاحقاً.")
			logrus.WithError(err).Warn("Veiled Eye scan failed")
			return
		}
		_ = sendTelegramMessage(token, chatID, output)
	case strings.HasPrefix(text, "/scan"):
		parts := strings.Fields(text)
		if len(parts) != 2 {
			_ = sendTelegramMessage(token, chatID, "طريقة الاستخدام:\n/scan +14155552671")
			return
		}
		number := parts[1]
		if len(number) < 7 || len(number) > 20 {
			_ = sendTelegramMessage(token, chatID, "❌ صيغة الرقم غير صحيحة. استخدم رمز الدولة، مثال: +14155552671")
			return
		}
		_ = sendTelegramMessage(token, chatID, "⏳ جارٍ تحليل المعلومات العامة للرقم: "+number)
		output, err := runPhoneInfogaScan(number)
		if err != nil {
			_ = sendTelegramMessage(token, chatID, "تعذر إكمال الفحص. تحقق من صيغة الرقم وإعدادات الخدمة.")
			logrus.WithError(err).Warn("PhoneInfoga scan failed")
			return
		}
		if len(output) > 3800 { output = output[:3800] + "\n… تم اختصار النتيجة." }
		if strings.TrimSpace(output) == "" { output = "لم يُرجع محرك الفحص نتائج نصية لهذا الرقم." }
		_ = sendTelegramMessage(token, chatID, "📋 نتيجة الفحص\n\n"+output)
	default:
		_ = sendTelegramMessage(token, chatID, "أرسل /help لعرض الأوامر.")
	}
}


func allowVeiledRequest(chatID int64) bool {
	veiledRateMu.Lock()
	defer veiledRateMu.Unlock()
	now := time.Now()
	if last, ok := veiledLastRequest[chatID]; ok && now.Sub(last) < 20*time.Second {
		return false
	}
	veiledLastRequest[chatID] = now
	return true
}

func runVeiledEyeScan(number string) (string, error) {
	workDir, err := os.MkdirTemp("", "veiled-eye-")
	if err != nil { return "", err }
	defer os.RemoveAll(workDir)

	outputPath := filepath.Join(workDir, "report.json")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, "veiled-eye", "scan",
		"--modules", "phone", "--no-chain", "--no-crossref",
		"--output", outputPath, number)
	cmd.Dir = workDir

	// The public bot runs Veiled Eye's offline phone metadata module only.
	// Account-registration checks and web searches are deliberately disabled.
	env := os.Environ()
	for _, key := range []string{"VEILED_HOME", "VEILED_PHONE_IGNORANT", "VEILED_PHONE_WEB", "VEILED_PHONE_REGION", "VEILED_QUIET"} {
		prefix := key + "="
		filtered := env[:0]
		for _, item := range env {
			if !strings.HasPrefix(item, prefix) { filtered = append(filtered, item) }
		}
		env = filtered
	}
	cmd.Env = append(env,
		"VEILED_HOME="+workDir,
		"VEILED_PHONE_IGNORANT=0",
		"VEILED_PHONE_WEB=0",
		"VEILED_PHONE_REGION=YE",
		"VEILED_QUIET=1",
	)
	if output, err := cmd.CombinedOutput(); err != nil {
		if ctx.Err() != nil { return "", errors.New("Veiled Eye scan timed out") }
		return "", fmt.Errorf("Veiled Eye command failed: %w: %s", err, strings.TrimSpace(string(output)))
	}

	data, err := os.ReadFile(outputPath)
	if err != nil { return "", err }
	var report map[string]map[string][]map[string]interface{}
	if err := json.Unmarshal(data, &report); err != nil { return "", err }
	moduleResults := report["phone"]
	records := moduleResults[number]
	if len(records) == 0 {
		for _, candidate := range moduleResults { records = candidate; break }
	}
	if len(records) < 4 { return "", errors.New("Veiled Eye returned an incomplete report") }
	raw, ok := records[3]["raw"].(map[string]interface{})
	if !ok { return "", errors.New("Veiled Eye did not return phone metadata") }
	numbers, ok := raw["numbers"].([]interface{})
	if !ok || len(numbers) == 0 { return "", errors.New("Veiled Eye returned no phone data") }
	info, ok := numbers[0].(map[string]interface{})
	if !ok { return "", errors.New("Veiled Eye returned an invalid phone record") }

	get := func(key string) string {
		if value, ok := info[key].(string); ok && value != "" { return value }
		return "غير متاح"
	}
	valid := "غير صالح أو غير معروف"
	if value, ok := info["valid"].(bool); ok && value { valid = "صالح" }
	timezones := "غير متاح"
	if values, ok := info["timezones"].([]interface{}); ok && len(values) > 0 {
		items := make([]string, 0, len(values))
		for _, value := range values { if s, ok := value.(string); ok { items = append(items, s) } }
		if len(items) > 0 { timezones = strings.Join(items, ", ") }
	}
	return "🔎 نتيجة Veiled Eye\n\n" +
		"الرقم: " + get("international") + "\n" +
		"الحالة: " + valid + "\n" +
		"الدولة: " + get("country") + "\n" +
		"المنطقة: " + get("region") + "\n" +
		"شركة الاتصالات: " + get("carrier") + "\n" +
		"نوع الخط: " + get("line_type") + "\n" +
		"المناطق الزمنية: " + timezones + "\n\n" +
		"ملاحظة: تم تعطيل فحوص الحسابات والبحث عبر الويب؛ النتيجة تقتصر على بيانات الرقم التقنية العامة.", nil
}

func runPhoneInfogaScan(number string) (string, error) {
	executable, err := os.Executable()
	if err != nil { return "", err }
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, executable, "scan", "--number", number)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil { return "", errors.New("scan timed out") }
		return "", fmt.Errorf("scan command failed: %w", err)
	}
	result := strings.TrimSpace(stdout.String())
	if result == "" { result = strings.TrimSpace(stderr.String()) }
	return result, nil
}

