package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strconv"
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

func init() {
	rootCmd.AddCommand(&cobra.Command{
		Use:   "bot",
		Short: "Run the restricted Telegram bot",
		RunE:  runTelegramBot,
	})
}

func runTelegramBot(cmd *cobra.Command, args []string) error {
	token := strings.TrimSpace(os.Getenv("TELEGRAM_BOT_TOKEN"))
	adminRaw := strings.TrimSpace(os.Getenv("TELEGRAM_ALLOWED_USER_ID"))
	if token == "" || adminRaw == "" {
		return errors.New("TELEGRAM_BOT_TOKEN and TELEGRAM_ALLOWED_USER_ID are required")
	}
	adminID, err := strconv.ParseInt(adminRaw, 10, 64)
	if err != nil || adminID <= 0 {
		return errors.New("TELEGRAM_ALLOWED_USER_ID must be a valid positive Telegram user ID")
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
	return pollTelegram(context.Background(), token, adminID)
}

func pollTelegram(ctx context.Context, token string, adminID int64) error {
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
			if update.Message.From.ID != adminID {
				_ = sendTelegramMessage(token, update.Message.Chat.ID, "⛔ هذا البوت خاص وغير متاح لهذا الحساب.")
				continue
			}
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
	if resp.StatusCode != http.StatusOK { return nil, fmt.Errorf("Telegram returned HTTP %s", resp.Status) }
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
				"/scan +14155552671 - فحص معلومات الرقم العامة\n\n"+
				"استخدم الخدمة فقط للأرقام التي تملك حق فحصها.")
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

var _ = url.QueryEscape
var _ sync.Mutex
