package main

import (
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-resty/resty/v2"
	"github.com/jmoiron/sqlx"
	"github.com/mdp/qrterminal/v3"
	"github.com/patrickmn/go-cache"
	"github.com/rs/zerolog/log"
	"github.com/skip2/go-qrcode"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/proto/waCompanionReg"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
)

// db field declaration as *sqlx.DB
type MyClient struct {
	WAClient                  *whatsmeow.Client
	eventHandlerID            uint32
	userID                    string
	token                     string
	subscriptions             []string
	db                        *sqlx.DB
	appStateRecoveryLock      sync.Mutex
	appStateFullSyncAttempted map[appstate.WAPatchName]time.Time
	// Offline-backlog window tracking for -skipoffline: connectedAt holds the
	// unix time of the last Connected event and offlineSyncDone flips true once
	// the server finishes flushing the offline queue (OfflineSyncCompleted).
	connectedAt     atomic.Int64
	offlineSyncDone atomic.Bool
	skippedOffline  atomic.Int64
	// Offline flush watchdog state: offlinePreviewAt is when the server
	// announced a pending offline backlog (0 = none pending) and
	// lastFlushReconnect is when the watchdog last forced a reconnect.
	offlinePreviewAt   atomic.Int64
	lastFlushReconnect atomic.Int64
}

// addSessionInfo adds the connected session information to the postmap
func (mycli *MyClient) addSessionInfo(postmap map[string]interface{}) {
	if mycli.WAClient.Store.ID != nil {
		sessionInfo := map[string]interface{}{
			"jid":    mycli.WAClient.Store.ID.String(),
			"userID": mycli.userID,
			"token":  mycli.token,
			"lid":    mycli.WAClient.Store.LID,
		}

		// Add device info if available
		if mycli.WAClient.Store.ID.Device != 0 {
			sessionInfo["device"] = mycli.WAClient.Store.ID.Device
		}

		// Add server info
		sessionInfo["server"] = mycli.WAClient.Store.ID.Server

		// Add pushname if available
		if mycli.WAClient.Store.PushName != "" {
			sessionInfo["pushName"] = mycli.WAClient.Store.PushName
		}

		postmap["Session"] = sessionInfo
	}
}

func sendToGlobalWebHook(jsonData []byte, token string, userID string) {
	jsonDataStr := string(jsonData)

	instance_name := ""
	userinfo, found := userinfocache.Get(token)
	if found {
		instance_name = userinfo.(Values).Get("Name")
	}

	if *globalWebhook != "" {
		log.Info().Str("url", *globalWebhook).Msg("Calling global webhook")
		// Add extra information for the global webhook
		globalData := map[string]string{
			"jsonData":     jsonDataStr,
			"token":        token,
			"userID":       userID,
			"instanceName": instance_name,
		}
		callHook(*globalWebhook, globalData, userID)
	}
}

func sendToUserWebHook(webhookurl string, path string, jsonData []byte, userID string, token string) {

	instance_name := ""
	userinfo, found := userinfocache.Get(token)
	if found {
		instance_name = userinfo.(Values).Get("Name")
	}
	data := map[string]string{
		"jsonData":     string(jsonData),
		"token":        token,
		"instanceName": instance_name,
	}

	log.Debug().Interface("webhookData", data).Msg("Data being sent to webhook")

	if webhookurl != "" {
		log.Info().Str("url", webhookurl).Msg("Calling user webhook")
		if path == "" {
			go callHook(webhookurl, data, userID)
		} else {
			// Create a channel to capture the error from the goroutine
			errChan := make(chan error, 1)
			go func() {
				err := callHookFile(webhookurl, data, userID, path)
				errChan <- err
			}()

			// Optionally handle the error from the channel (if needed)
			if err := <-errChan; err != nil {
				log.Error().Err(err).Msg("Error calling hook file")
			}
		}
	} else {
		log.Warn().Str("userid", userID).Msg("No webhook set for user")
	}
}

func updateAndGetUserSubscriptions(mycli *MyClient) ([]string, error) {
	// Get updated events from cache/database
	currentEvents := ""
	userinfo2, found2 := userinfocache.Get(mycli.token)
	if found2 {
		currentEvents = userinfo2.(Values).Get("Events")
	} else {
		// If not in cache, get from database
		if err := mycli.db.Get(&currentEvents, "SELECT events FROM users WHERE id=$1", mycli.userID); err != nil {
			log.Warn().Err(err).Str("userID", mycli.userID).Msg("Could not get events from DB")
			return nil, err // Propagate the error
		}
	}

	// Update client subscriptions if changed
	eventarray := strings.Split(currentEvents, ",")
	var subscribedEvents []string
	if len(eventarray) == 1 && eventarray[0] == "" {
		subscribedEvents = []string{}
	} else {
		for _, arg := range eventarray {
			arg = strings.TrimSpace(arg)
			if arg != "" && Find(supportedEventTypes, arg) {
				subscribedEvents = append(subscribedEvents, arg)
			}
		}
	}

	// Update the client subscriptions
	mycli.subscriptions = subscribedEvents

	return subscribedEvents, nil
}

func getUserWebhookUrl(token string) string {
	webhookurl := ""
	myuserinfo, found := userinfocache.Get(token)
	if !found {
		log.Warn().Str("token", token).Msg("Could not call webhook as there is no user for this token")
	} else {
		webhookurl = myuserinfo.(Values).Get("Webhook")
	}
	return webhookurl
}

func sendEventWithWebHook(mycli *MyClient, postmap map[string]interface{}, path string) {
	webhookurl := getUserWebhookUrl(mycli.token)

	// Get updated events from cache/database
	subscribedEvents, err := updateAndGetUserSubscriptions(mycli)
	if err != nil {
		return
	}

	eventType, ok := postmap["type"].(string)
	if !ok {
		log.Error().Msg("Event type is not a string in postmap")
		return
	}

	// Log subscription details for debugging
	log.Debug().
		Str("userID", mycli.userID).
		Str("eventType", eventType).
		Strs("subscribedEvents", subscribedEvents).
		Msg("Checking event subscription")

	// Check if the current event is in the subscriptions
	checkIfSubscribedInEvent := checkIfSubscribedToEvent(subscribedEvents, postmap["type"].(string), mycli.userID)
	if !checkIfSubscribedInEvent {
		return
	}

	// Prepare webhook data
	jsonData, err := json.Marshal(postmap)
	if err != nil {
		log.Error().Err(err).Msg("Failed to marshal postmap to JSON")
		return
	}

	// Call user webhook if configured
	sendToUserWebHook(webhookurl, path, jsonData, mycli.userID, mycli.token)

	// Get global webhook if configured
	go sendToGlobalWebHook(jsonData, mycli.token, mycli.userID)

	go sendToGlobalRabbit(jsonData)
}

// processMessageAsync processes the entire message asynchronously
// This prevents blocking the main event handler during message processing
func (mycli *MyClient) processMessageAsync(evt *events.Message) {
	defer func() {
		if r := recover(); r != nil {
			log.Error().Interface("panic", r).Str("messageID", evt.Info.ID).Msg("Recovered from panic in async message processing")
		}
	}()

	txtid := mycli.userID
	postmap := make(map[string]interface{})
	postmap["event"] = evt
	postmap["type"] = "Message"

	switch classifyGroupStatus(evt) {
	case groupStatusAddOn:
		// Reação ou exclusão de um status: não é mensagem do chat.
		log.Debug().Str("id", evt.Info.ID).Str("source", evt.Info.SourceString()).Msg("Ignoring group status add-on")
		return
	case groupStatusPost:
		postmap["isGroupStatus"] = true
	}

	var s3Config struct {
		Enabled       string `db:"s3_enabled"`
		MediaDelivery string `db:"media_delivery"`
	}

	lastMessageCache.Set(mycli.userID, &evt.Info, cache.DefaultExpiration)
	myuserinfo, found := userinfocache.Get(mycli.token)
	if !found {
		err := mycli.db.Get(&s3Config, "SELECT CASE WHEN s3_enabled = 1 THEN 'true' ELSE 'false' END AS s3_enabled, media_delivery FROM users WHERE id = $1", txtid)
		if err != nil {
			log.Error().Err(err).Msg("onMessage Failed to get S3 config from DB as it was not on cache")
			s3Config.Enabled = "false"
			s3Config.MediaDelivery = "base64"
		}
	} else {
		s3Config.Enabled = myuserinfo.(Values).Get("S3Enabled")
		s3Config.MediaDelivery = myuserinfo.(Values).Get("MediaDelivery")
	}

	metaParts := []string{fmt.Sprintf("pushname: %s", evt.Info.PushName), fmt.Sprintf("timestamp: %s", evt.Info.Timestamp)}
	if evt.Info.Type != "" {
		metaParts = append(metaParts, fmt.Sprintf("type: %s", evt.Info.Type))
	}
	if evt.Info.Category != "" {
		metaParts = append(metaParts, fmt.Sprintf("category: %s", evt.Info.Category))
	}
	if evt.IsViewOnce {
		metaParts = append(metaParts, "view once")
	}
	if evt.IsEphemeral {
		metaParts = append(metaParts, "ephemeral")
	}

	log.Info().Str("id", evt.Info.ID).Str("source", evt.Info.SourceString()).Str("parts", strings.Join(metaParts, ", ")).Msg("Message Received (async processing)")

	// Extract message text content
	var messageText string
	if conv := evt.Message.GetConversation(); conv != "" {
		messageText = conv
	} else if ext := evt.Message.GetExtendedTextMessage(); ext != nil && ext.GetText() != "" {
		messageText = ext.GetText()
	}

	if messageText != "" {
		postmap["body"] = messageText
	}

	// Add media type information WITHOUT downloading (for performance)
	if evt.Message.GetImageMessage() != nil {
		postmap["mediaType"] = "image"
		postmap["mimeType"] = evt.Message.GetImageMessage().GetMimetype()
	} else if evt.Message.GetVideoMessage() != nil {
		postmap["mediaType"] = "video"
		postmap["mimeType"] = evt.Message.GetVideoMessage().GetMimetype()
	} else if evt.Message.GetAudioMessage() != nil {
		postmap["mediaType"] = "audio"
		postmap["mimeType"] = evt.Message.GetAudioMessage().GetMimetype()
	} else if evt.Message.GetDocumentMessage() != nil {
		postmap["mediaType"] = "document"
		postmap["mimeType"] = evt.Message.GetDocumentMessage().GetMimetype()
		if evt.Message.GetDocumentMessage().FileName != nil {
			postmap["fileName"] = *evt.Message.GetDocumentMessage().FileName
		}
	} else if evt.Message.GetStickerMessage() != nil {
		postmap["mediaType"] = "sticker"
		postmap["mimeType"] = evt.Message.GetStickerMessage().GetMimetype()
	}

	// Add basic message info
	postmap["from"] = evt.Info.Sender.String()
	postmap["to"] = evt.Info.Chat.String()
	postmap["id"] = evt.Info.ID
	postmap["timestamp"] = evt.Info.Timestamp.Unix()

	// Add session info (own JID/number)
	mycli.addSessionInfo(postmap)

	// Check if message is from a group and add group metadata
	if evt.Info.IsGroup {
		groupJID := evt.Info.Chat
		cacheKey := groupJID.String()

		// Try to get from cache first
		var groupMetadata map[string]interface{}
		if cached, found := groupInfoCache.Get(cacheKey); found {
			groupMetadata = cached.(map[string]interface{})
			log.Debug().Str("groupJID", groupJID.String()).Msg("Using cached group info")
		} else {
			// Not in cache, fetch from WhatsApp
			groupInfo, err := mycli.WAClient.GetGroupInfo(context.Background(), groupJID)
			if err != nil {
				log.Warn().Err(err).Str("groupJID", groupJID.String()).Msg("Failed to get group info for webhook")
			} else {
				log.Debug().Str("groupJID", groupJID.String()).Msg("Fetched fresh group info from WhatsApp")
				// Build participants array with detailed info
				participants := make([]map[string]interface{}, 0, len(groupInfo.Participants))
				for _, participant := range groupInfo.Participants {
					participantData := map[string]interface{}{
						"id":           participant.JID.String(),
						"isAdmin":      participant.IsAdmin,
						"isSuperAdmin": participant.IsSuperAdmin,
						"phoneNumber":  participant.PhoneNumber,
					}

					// Add LID if available
					if !participant.LID.IsEmpty() {
						participantData["lid"] = participant.LID.String()
					}

					participants = append(participants, participantData)
				}

				groupMetadata = map[string]interface{}{
					"id":             groupInfo.JID.String(),
					"subject":        groupInfo.Name,
					"subjectOwner":   groupInfo.OwnerJID.String(),
					"participants":   participants,
					"size":           len(groupInfo.Participants),
					"isAnnounce":     groupInfo.IsAnnounce,
					"isLocked":       groupInfo.IsLocked,
					"desc":           groupInfo.GroupTopic.Topic,
					"addressingMode": groupInfo.AddressingMode,
				}

				// Cache the group metadata for 5 minutes
				groupInfoCache.Set(cacheKey, groupMetadata, cache.DefaultExpiration)
			}
		}

		if groupMetadata != nil {
			postmap["groupMetadata"] = groupMetadata
		}
	}

	// Send webhook
	sendEventWithWebHook(mycli, postmap, "")
}

func checkIfSubscribedToEvent(subscribedEvents []string, eventType string, userId string) bool {
	// Special case: HistorySync is excluded when "All" is selected
	if eventType == "HistorySync" && Find(subscribedEvents, "All") && !Find(subscribedEvents, "HistorySync") {
		log.Warn().
			Str("type", eventType).
			Strs("subscribedEvents", subscribedEvents).
			Str("userID", userId).
			Msg("Skipping HistorySync webhook. HistorySync is disabled when 'All' is selected")
		return false
	}

	if !Find(subscribedEvents, eventType) && !Find(subscribedEvents, "All") {
		log.Warn().
			Str("type", eventType).
			Strs("subscribedEvents", subscribedEvents).
			Str("userID", userId).
			Msg("Skipping webhook. Not subscribed for this type")
		return false
	}
	return true
}

// startWakeupScheduler runs a periodic task to wake up all connected sessions
// This prevents WhatsApp from disconnecting sessions after ~15 days of inactivity
func (s *server) startWakeupScheduler() {
	interval := time.Duration(*wakeupInterval) * time.Hour
	log.Info().Dur("interval", interval).Msg("Starting session wake-up scheduler")

	// Run immediately on startup after a small delay to let sessions connect
	time.Sleep(30 * time.Second)
	s.wakeupAllSessions()
	s.purgeOldMessageSecrets()

	// Then run periodically
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for range ticker.C {
		s.wakeupAllSessions()
		s.purgeOldMessageSecrets()
	}
}

// startOfflineFlushWatchdog recovers sessions whose offline backlog flush
// stalls. Symptom (seen live on heavy accounts): the server announces the
// backlog (<ib><offline_preview count="N">), pushes a handful of nodes and
// then stops sending — the session looks connected, sends fine, but never
// receives the pending nor new messages, and OfflineSyncCompleted never
// arrives. A disconnect+connect reliably restarts the server-side flush, so
// this loop watches for a preview without a completion within
// offlineFlushTimeout and forces exactly that, with a cooldown so a genuinely
// slow flush isn't hammered.
func (s *server) startOfflineFlushWatchdog() {
	const (
		checkInterval       = 60 * time.Second
		offlineFlushTimeout = 3 * time.Minute
		reconnectCooldown   = 10 * time.Minute
	)
	log.Info().Msg("Starting offline flush watchdog")
	for range time.Tick(checkInterval) {
		now := time.Now().Unix()
		for userID, mycli := range clientManager.ListMyClients() {
			previewAt := mycli.offlinePreviewAt.Load()
			if previewAt == 0 || now-previewAt < int64(offlineFlushTimeout/time.Second) {
				continue
			}
			if now-mycli.lastFlushReconnect.Load() < int64(reconnectCooldown/time.Second) {
				continue
			}
			client := mycli.WAClient
			if client == nil || !client.IsConnected() || !client.IsLoggedIn() {
				continue
			}
			mycli.lastFlushReconnect.Store(now)
			mycli.offlinePreviewAt.Store(0)
			log.Warn().
				Str("userid", userID).
				Time("preview_at", time.Unix(previewAt, 0)).
				Msg("Offline flush stalled (no OfflineSyncCompleted), forcing reconnect")
			go func(c *whatsmeow.Client, uid string) {
				c.Disconnect()
				time.Sleep(3 * time.Second)
				if err := c.Connect(); err != nil {
					log.Error().Err(err).Str("userid", uid).Msg("Watchdog reconnect failed")
				} else {
					log.Info().Str("userid", uid).Msg("Watchdog reconnect issued after stalled offline flush")
				}
			}(client, userID)
		}
	}
}

// purgeOldMessageSecrets deletes whatsmeow_message_secrets older than 7 days.
// These keys are only needed to decrypt in-flight retries; after delivery via
// webhook they are useless and accumulate indefinitely without this cleanup.
func (s *server) purgeOldMessageSecrets() {
	var (
		result sql.Result
		err    error
	)

	if s.db.DriverName() == "sqlite" {
		result, err = s.db.Exec(
			"DELETE FROM whatsmeow_message_secrets WHERE created_at < datetime('now', '-7 days')",
		)
	} else {
		result, err = s.db.Exec(
			"DELETE FROM whatsmeow_message_secrets WHERE created_at < NOW() - INTERVAL '7 days'",
		)
	}

	if err != nil {
		log.Error().Err(err).Msg("Failed to purge old message secrets")
		return
	}

	affected, _ := result.RowsAffected()
	if affected > 0 {
		log.Info().Int64("deleted", affected).Msg("Purged old whatsmeow_message_secrets")
	}
}

// wakeupAllSessions sends presence to all connected sessions to keep them alive
func (s *server) wakeupAllSessions() {
	log.Info().Msg("Starting session wake-up cycle")

	// Get all connected users from database
	rows, err := s.db.Queryx("SELECT id, token, jid FROM users WHERE connected=1")
	if err != nil {
		log.Error().Err(err).Msg("Failed to query connected users for wake-up")
		return
	}
	defer rows.Close()

	wokenUp := 0
	failed := 0

	for rows.Next() {
		var userID, token, jid string
		if err := rows.Scan(&userID, &token, &jid); err != nil {
			log.Error().Err(err).Msg("Failed to scan user row for wake-up")
			continue
		}

		// Get the client from manager
		client := clientManager.GetWhatsmeowClient(userID)
		if client == nil {
			log.Warn().Str("userID", userID).Str("jid", jid).Msg("No client found for wake-up")
			failed++
			continue
		}

		// Check if client is actually connected
		if !client.IsConnected() {
			log.Warn().Str("userID", userID).Str("jid", jid).Msg("Client not connected, skipping wake-up")
			failed++
			continue
		}

		// Send presence available
		err := client.SendPresence(context.Background(), types.PresenceAvailable)
		if err != nil {
			log.Error().Err(err).Str("userID", userID).Str("jid", jid).Msg("Failed to send available presence during wake-up")
			failed++
			continue
		}

		log.Debug().Str("userID", userID).Str("jid", jid).Msg("Sent available presence for wake-up")

		// Wait a short time before going unavailable (to let the presence sync)
		time.Sleep(3 * time.Second)

		// Send presence unavailable to go back offline
		err = client.SendPresence(context.Background(), types.PresenceUnavailable)
		if err != nil {
			log.Warn().Err(err).Str("userID", userID).Str("jid", jid).Msg("Failed to send unavailable presence during wake-up")
			// Don't count as failed since the main purpose (wake-up) was achieved
		} else {
			log.Debug().Str("userID", userID).Str("jid", jid).Msg("Sent unavailable presence after wake-up")
		}

		wokenUp++

		// Small delay between sessions to avoid rate limiting
		time.Sleep(500 * time.Millisecond)
	}

	if err := rows.Err(); err != nil {
		log.Error().Err(err).Msg("Error iterating user rows for wake-up")
	}

	log.Info().Int("wokenUp", wokenUp).Int("failed", failed).Msg("Completed session wake-up cycle")
}

// Connects to Whatsapp Websocket on server startup if last state was connected
func (s *server) connectOnStartup() {
	rows, err := s.db.Queryx("SELECT id,name,token,jid,webhook,events,proxy_url,CASE WHEN s3_enabled THEN 'true' ELSE 'false' END AS s3_enabled,media_delivery FROM users WHERE connected=1")
	if err != nil {
		log.Error().Err(err).Msg("DB Problem")
		return
	}
	defer rows.Close()
	for rows.Next() {
		txtid := ""
		token := ""
		jid := ""
		name := ""
		webhook := ""
		events := ""
		proxy_url := ""
		s3_enabled := ""
		media_delivery := ""
		err = rows.Scan(&txtid, &name, &token, &jid, &webhook, &events, &proxy_url, &s3_enabled, &media_delivery)
		if err != nil {
			log.Error().Err(err).Msg("DB Problem")
			return
		} else {
			log.Info().Str("token", token).Msg("Connect to Whatsapp on startup")
			v := Values{map[string]string{
				"Id":            txtid,
				"Name":          name,
				"Jid":           jid,
				"Webhook":       webhook,
				"Token":         token,
				"Proxy":         proxy_url,
				"Events":        events,
				"S3Enabled":     s3_enabled,
				"MediaDelivery": media_delivery,
			}}
			userinfocache.Set(token, v, cache.NoExpiration)
			// Gets and set subscription to webhook events
			eventarray := strings.Split(events, ",")

			var subscribedEvents []string
			if len(eventarray) == 1 && eventarray[0] == "" {
				subscribedEvents = []string{}
			} else {
				for _, arg := range eventarray {
					if !Find(supportedEventTypes, arg) {
						log.Warn().Str("Type", arg).Msg("Event type discarded")
						continue
					}
					if !Find(subscribedEvents, arg) {
						subscribedEvents = append(subscribedEvents, arg)
					}
				}

			}
			eventstring := strings.Join(subscribedEvents, ",")
			log.Info().Str("events", eventstring).Str("jid", jid).Msg("Attempt to connect")
			killchannel[txtid] = make(chan bool)
			go s.startClient(txtid, jid, token, subscribedEvents)
			// Stagger session startups. Launching hundreds of sessions in the
			// same instant stampedes Postgres (device fetch per session) and the
			// WhatsApp servers (simultaneous logins + offline flushes), which is
			// what made the whole service sluggish right after a restart.
			time.Sleep(100 * time.Millisecond)

			// Initialize S3 client if configured
			go func(userID string) {
				var s3Config struct {
					Enabled       bool   `db:"s3_enabled"`
					Endpoint      string `db:"s3_endpoint"`
					Region        string `db:"s3_region"`
					Bucket        string `db:"s3_bucket"`
					AccessKey     string `db:"s3_access_key"`
					SecretKey     string `db:"s3_secret_key"`
					PathStyle     bool   `db:"s3_path_style"`
					PublicURL     string `db:"s3_public_url"`
					RetentionDays int    `db:"s3_retention_days"`
				}

				err := s.db.Get(&s3Config, `
					SELECT s3_enabled, s3_endpoint, s3_region, s3_bucket, 
						   s3_access_key, s3_secret_key, s3_path_style, 
						   s3_public_url, s3_retention_days
					FROM users WHERE id = $1`, userID)

				if err != nil {
					log.Error().Err(err).Str("userID", userID).Msg("Failed to get S3 config")
					return
				}

				if s3Config.Enabled {
					config := &S3Config{
						Enabled:       s3Config.Enabled,
						Endpoint:      s3Config.Endpoint,
						Region:        s3Config.Region,
						Bucket:        s3Config.Bucket,
						AccessKey:     s3Config.AccessKey,
						SecretKey:     s3Config.SecretKey,
						PathStyle:     s3Config.PathStyle,
						PublicURL:     s3Config.PublicURL,
						RetentionDays: s3Config.RetentionDays,
					}

					err = GetS3Manager().InitializeS3Client(userID, config)
					if err != nil {
						log.Error().Err(err).Str("userID", userID).Msg("Failed to initialize S3 client on startup")
					} else {
						log.Info().Str("userID", userID).Msg("S3 client initialized on startup")
					}
				}
			}(txtid)
		}
	}
	err = rows.Err()
	if err != nil {
		log.Error().Err(err).Msg("DB Problem")
	}
}

func parseJID(arg string) (types.JID, bool) {
	if arg[0] == '+' {
		arg = arg[1:]
	}
	if !strings.ContainsRune(arg, '@') {
		return types.NewJID(arg, types.DefaultUserServer), true
	} else {
		recipient, err := types.ParseJID(arg)
		if err != nil {
			log.Error().Err(err).Msg("Invalid JID")
			return recipient, false
		} else if recipient.User == "" {
			log.Error().Err(err).Msg("Invalid JID no server specified")
			return recipient, false
		}
		return recipient, true
	}
}

func (s *server) startClient(userID string, textjid string, token string, subscriptions []string) {
	log.Info().Str("userid", userID).Str("jid", textjid).Msg("Starting websocket connection to Whatsapp")

	var deviceStore *store.Device
	var err error

	// First handle the device store initialization
	if textjid != "" {
		jid, _ := parseJID(textjid)
		deviceStore, err = container.GetDevice(context.Background(), jid)
		if err != nil {
			// DB error (e.g. Postgres "too many clients already"). Do NOT fall
			// back to a fresh device here — that would drop a still-valid login
			// and force the session to re-pair via QR. Skip it; connectOnStartup
			// / reconnect will retry once the DB has free connections again.
			log.Error().Err(err).Str("jid", textjid).Str("userid", userID).Msg("Failed to load device, skipping session for now")
			return
		}
		if deviceStore == nil {
			log.Warn().Str("jid", textjid).Msg("No stored device for jid, creating new device")
			deviceStore = container.NewDevice()
		}
	} else {
		log.Warn().Msg("No jid found. Creating new device")
		deviceStore = container.NewDevice()
	}

	if deviceStore == nil {
		log.Warn().Msg("No store found. Creating new one")
		deviceStore = container.NewDevice()
	}

	// Tag the whatsmeow logger with the session's userID so its internal logs
	// (decrypt errors, handler queue stalls, connection state, etc.) can be
	// filtered per session, e.g. `grep Client/<userID>` in the container logs.
	clientLog := waLog.Stdout(fmt.Sprintf("Client/%s", userID), *waDebug, *colorOutput)

	// Create the client with initialized deviceStore
	var client *whatsmeow.Client
	if *waDebug != "" {
		client = whatsmeow.NewClient(deviceStore, clientLog)
	} else {
		client = whatsmeow.NewClient(deviceStore, nil)
	}
	// SynchronousAck=true: only acknowledge a message to WhatsApp after our event
	// handlers have run. If processing is stalled (e.g. the DB is momentarily
	// unavailable), the message stays unacked, so the server re-delivers it after
	// a reconnect instead of it being silently lost. This gives at-least-once
	// delivery and is what makes a manual disconnect/reconnect flush the backlog.
	client.SynchronousAck = true
	client.AutomaticMessageRerequestFromPhone = true
	client.SendReportingTokens = true

	// Keep the WhatsApp server delivering messages in real time even though the
	// Connected handler marks the session as unavailable/invisible. Without this,
	// going unavailable makes the client send "inactive" delivery receipts, which
	// the server reads as the device being offline — it then stops pushing
	// real-time messages and only flushes them on the next reconnect (the classic
	// "receives the backlog, then goes silent" symptom). Forcing active delivery
	// receipts keeps the message stream flowing while the presence stays
	// unavailable, so the bot receives reliably AND stays invisible. This survives
	// SendPresence(unavailable) because it sets the internal counter to 2, and the
	// unavailable path only clears it when it's exactly 1.
	client.SetForceActiveDeliveryReceipts(true)

	// Disable automatic history sync to improve performance and reduce bandwidth
	// When set to true, history sync must be manually requested via /session/history endpoint
	client.ManualHistorySyncDownload = true
	log.Info().Msg("Automatic history sync disabled - manual download only")

	// Register the client with the manager. The device store was already loaded
	// (or created) above and the client was built with it, so we do NOT re-fetch
	// it here — the previous code did a second GetDevice that panicked on any DB
	// error, crashing the whole process (and every other session) whenever
	// Postgres was momentarily out of connections.
	clientManager.SetWhatsmeowClient(userID, client)

	store.DeviceProps.PlatformType = waCompanionReg.DeviceProps_CHROME.Enum()
	store.DeviceProps.Os = osName
	mycli := MyClient{
		WAClient:                  client,
		eventHandlerID:            1,
		userID:                    userID,
		token:                     token,
		subscriptions:             subscriptions,
		db:                        s.db,
		appStateFullSyncAttempted: make(map[appstate.WAPatchName]time.Time),
	}
	mycli.eventHandlerID = mycli.WAClient.AddEventHandlerWithSuccessStatus(mycli.myEventHandler)

	// CORREÇÃO: Armazenar o MyClient no clientManager
	clientManager.SetMyClient(userID, &mycli)

	httpClient := resty.New()
	httpClient.SetRedirectPolicy(resty.FlexibleRedirectPolicy(15))
	if *waDebug == "DEBUG" {
		httpClient.SetDebug(true)
	}
	httpClient.SetTimeout(30 * time.Second)
	httpClient.SetTLSClientConfig(&tls.Config{InsecureSkipVerify: true})
	httpClient.OnError(func(req *resty.Request, err error) {
		if v, ok := err.(*resty.ResponseError); ok {
			// v.Response contains the last response from the server
			// v.Err contains the original error
			log.Debug().Str("response", v.Response.String()).Msg("resty error")
			log.Error().Err(v.Err).Msg("resty error")
		}
	})

	// Proxy configured for this session (users.proxy_url, NULL/empty = none).
	// It must be applied to the whatsmeow client itself — that is what routes the
	// WhatsApp websocket and media transfers through the proxy. Previously only
	// the resty client (webhooks) got it, so the WhatsApp connection kept using
	// the server's own IP even with a proxy configured.
	var proxyURL sql.NullString
	err = s.db.Get(&proxyURL, "SELECT proxy_url FROM users WHERE id=$1", userID)
	if err != nil {
		log.Error().Err(err).Str("userid", userID).Msg("Failed to read proxy_url")
	} else if proxyURL.Valid && proxyURL.String != "" {
		if perr := client.SetProxyAddress(proxyURL.String); perr != nil {
			log.Error().Err(perr).Str("userid", userID).Msg("Invalid proxy_url, connecting without proxy")
		} else {
			log.Info().Str("userid", userID).Str("proxy", redactProxyURL(proxyURL.String)).Msg("WhatsApp connection routed through proxy")
		}
		httpClient.SetProxy(proxyURL.String)
	}
	clientManager.SetHTTPClient(userID, httpClient)

	// Check if we have stored credentials (ID is not nil means we have a previous session)
	if client.Store.ID == nil {
		// No ID stored, new login - generate QR code
		log.Info().Msg("No stored credentials found. Starting QR code login process")
		qrChan, err := client.GetQRChannel(context.Background())
		if err != nil {
			// This error means that we're already logged in, so ignore it.
			if !errors.Is(err, whatsmeow.ErrQRStoreContainsID) {
				log.Error().Err(err).Msg("Failed to get QR channel")
				return
			}
		} else {
			err = client.Connect() // Si no conectamos no se puede generar QR
			if err != nil {
				log.Error().Err(err).Msg("Failed to connect client for QR generation")
				return
			}

			myuserinfo, found := userinfocache.Get(token)

			for evt := range qrChan {
				if evt.Event == "code" {
					// Display QR code in terminal (useful for testing/developing)
					if *logType != "json" {
						qrterminal.GenerateHalfBlock(evt.Code, qrterminal.L, os.Stdout)
						fmt.Println("QR code:\n", evt.Code)
					}
					// Store encoded/embeded base64 QR on database for retrieval with the /qr endpoint
					image, _ := qrcode.Encode(evt.Code, qrcode.Medium, 256)
					base64qrcode := "data:image/png;base64," + base64.StdEncoding.EncodeToString(image)
					sqlStmt := `UPDATE users SET qrcode=$1 WHERE id=$2`
					_, err := s.db.Exec(sqlStmt, base64qrcode, userID)
					if err != nil {
						log.Error().Err(err).Msg(sqlStmt)
					} else {
						if found {
							v := updateUserInfo(myuserinfo, "Qrcode", base64qrcode)
							userinfocache.Set(token, v, cache.NoExpiration)
							log.Info().Str("qrcode", base64qrcode).Msg("update cache userinfo with qr code")
						}
					}

					//send QR code with webhook
					postmap := make(map[string]interface{})
					postmap["event"] = evt.Event
					postmap["qrCodeBase64"] = base64qrcode
					postmap["type"] = "QR"

					sendEventWithWebHook(&mycli, postmap, "")

				} else if evt.Event == "timeout" {
					// Clear QR code from DB on timeout
					log.Warn().Msg("QR code timeout - no scan detected")
					sqlStmt := `UPDATE users SET qrcode='', connected=0 WHERE id=$1`
					_, err := s.db.Exec(sqlStmt, userID)
					if err != nil {
						log.Error().Err(err).Msg(sqlStmt)
					} else {
						if found {
							v := updateUserInfo(myuserinfo, "Qrcode", "")
							userinfocache.Set(token, v, cache.NoExpiration)
						}
					}
					log.Warn().Msg("QR timeout - cleaning up and stopping client")
					clientManager.DeleteWhatsmeowClient(userID)
					clientManager.DeleteMyClient(userID)
					clientManager.DeleteHTTPClient(userID)
					if ch, ok := killchannel[userID]; ok {
						ch <- true
						delete(killchannel, userID)
					}
					return
				} else if evt.Event == "success" {
					log.Info().Msg("QR pairing ok!")
					// Clear QR code after pairing
					sqlStmt := `UPDATE users SET qrcode='', connected=1 WHERE id=$1`
					_, err := s.db.Exec(sqlStmt, userID)
					if err != nil {
						log.Error().Err(err).Msg(sqlStmt)
					} else {
						if found {
							v := updateUserInfo(myuserinfo, "Qrcode", "")
							userinfocache.Set(token, v, cache.NoExpiration)
						}
					}
				} else {
					log.Info().Str("event", evt.Event).Msg("Login event")
				}
			}
		}

	} else {
		// Already logged in, just connect with stored credentials
		log.Info().Str("jid", client.Store.ID.String()).Msg("Stored credentials found. Attempting to reconnect with saved session")

		// Retry logic for initial connection
		for i := 0; i < 10; i++ {
			err = client.Connect()
			if err == nil {
				break
			}
			log.Warn().Err(err).Int("attempt", i+1).Msg("Failed to connect, retrying...")
			time.Sleep(time.Duration(i*2+2) * time.Second)
		}

		if err != nil {
			log.Error().Err(err).Str("jid", client.Store.ID.String()).Msg("Failed to connect with stored credentials after retries")
			// Don't panic - just log and return so the client can be manually reconnected
			// The session data is still intact and can be used later
			sqlStmt := `UPDATE users SET connected=0 WHERE id=$1`
			_, dbErr := s.db.Exec(sqlStmt, userID)
			if dbErr != nil {
				log.Error().Err(dbErr).Msg("Failed to update connected status in DB")
			}
			return
		}
		log.Info().Str("jid", client.Store.ID.String()).Msg("Successfully reconnected with stored credentials")
	}

	// Keep connected client live until disconnected/killed
	kchan := killchannel[userID]
	for {
		select {
		case <-kchan:
			log.Info().Str("userid", userID).Msg("Received kill signal")
			client.Disconnect()
			clientManager.DeleteWhatsmeowClient(userID)
			clientManager.DeleteMyClient(userID)
			clientManager.DeleteHTTPClient(userID)
			sqlStmt := `UPDATE users SET qrcode='', connected=0 WHERE id=$1`
			_, err := s.db.Exec(sqlStmt, userID)
			if err != nil {
				log.Error().Err(err).Msg(sqlStmt)
			}
			return
		default:
			time.Sleep(1000 * time.Millisecond)
			//log.Info().Str("jid",textjid).Msg("Loop the loop")
		}
	}
}

func fileToBase64(filepath string) (string, string, error) {
	data, err := os.ReadFile(filepath)
	if err != nil {
		return "", "", err
	}
	mimeType := http.DetectContentType(data)
	return base64.StdEncoding.EncodeToString(data), mimeType, nil
}

func (mycli *MyClient) handleWAAppStateSyncComplete(evt *events.AppStateSyncComplete) {
	if len(mycli.WAClient.Store.PushName) > 0 && evt.Name == appstate.WAPatchCriticalBlock {
		err := mycli.WAClient.SendPresence(context.Background(), types.PresenceUnavailable)
		if err != nil {
			log.Warn().Err(err).Msg("Failed to send presence after app state sync")
		}
	}

	mycli.appStateRecoveryLock.Lock()
	defer mycli.appStateRecoveryLock.Unlock()

	if ts, exists := mycli.appStateFullSyncAttempted[evt.Name]; exists {
		delete(mycli.appStateFullSyncAttempted, evt.Name)
		log.Debug().
			Time("full_sync_ts", ts).
			Str("patch_name", string(evt.Name)).
			Uint64("patch_version", evt.Version).
			Msg("Unmarked app state full sync attempted after successful sync")
	}
}

func (mycli *MyClient) handleWAAppStateSyncError(evt *events.AppStateSyncError) {
	mycli.appStateRecoveryLock.Lock()
	lastFullSync := mycli.appStateFullSyncAttempted[evt.Name]
	if !evt.FullSync {
		if !lastFullSync.IsZero() {
			mycli.appStateRecoveryLock.Unlock()
			log.Debug().
				Err(evt.Error).
				Time("last_full_sync_attempt", lastFullSync).
				Str("patch_name", string(evt.Name)).
				Msg("App state sync failed, but full sync already attempted")
			return
		}
		mycli.appStateFullSyncAttempted[evt.Name] = time.Now()
		mycli.appStateRecoveryLock.Unlock()

		log.Info().
			Err(evt.Error).
			Str("patch_name", string(evt.Name)).
			Msg("Trying full sync for app state after partial sync error")

		go func() {
			err := mycli.WAClient.FetchAppState(context.Background(), evt.Name, true, false)
			if err != nil {
				log.Error().Err(err).Str("patch_name", string(evt.Name)).Msg("Full app state sync failed")
			} else {
				log.Debug().Str("patch_name", string(evt.Name)).Msg("Full app state sync succeeded")
			}
		}()
		return
	}
	mycli.appStateRecoveryLock.Unlock()

	log.Info().
		Err(evt.Error).
		Str("patch_name", string(evt.Name)).
		Msg("Trying recovery for app state after full sync error")

	go func() {
		resp, err := mycli.WAClient.SendPeerMessage(context.Background(), whatsmeow.BuildAppStateRecoveryRequest(evt.Name))
		if err != nil {
			log.Error().Err(err).Str("patch_name", string(evt.Name)).Msg("Failed to send app state recovery request")
		} else {
			log.Debug().
				Str("patch_name", string(evt.Name)).
				Str("message_id", resp.ID).
				Time("message_ts", resp.Timestamp).
				Msg("Sent app state recovery request")
		}
	}()
}

func (mycli *MyClient) myEventHandler(rawEvt interface{}) bool {
	txtid := mycli.userID
	postmap := make(map[string]interface{})
	postmap["event"] = rawEvt
	dowebhook := 0
	path := ""

	switch evt := rawEvt.(type) {
	case *events.AppStateSyncComplete:
		mycli.handleWAAppStateSyncComplete(evt)
		return true
	case *events.AppStateSyncError:
		mycli.handleWAAppStateSyncError(evt)
		return false
	case *events.Connected, *events.PushNameSetting:
		if _, isConnected := rawEvt.(*events.Connected); isConnected {
			// Open a new offline-backlog window: until the server signals
			// OfflineSyncCompleted, messages older than this instant are backlog.
			mycli.connectedAt.Store(time.Now().Unix())
			mycli.offlineSyncDone.Store(false)
			mycli.offlinePreviewAt.Store(0)
		}
		postmap["type"] = "Connected"
		dowebhook = 1
		// Add session info
		mycli.addSessionInfo(postmap)

		// Re-assert active mode. whatsmeow sends SetPassive(false) automatically
		// right after connecting, but if that IQ fails it only logs a warning and
		// the device stays PASSIVE: connected and able to send, but the WhatsApp
		// server never delivers incoming messages to it. That leaves a session
		// silently unable to receive (can send, can list groups, keepalive works,
		// but no message stanzas arrive). Retry it here so a transient failure at
		// connect time — e.g. during a StreamReplaced churn — doesn't wedge the
		// session in passive mode. SetPassive doesn't need a pushname, so do it
		// before the pushname check below.
		go func() {
			for i := 0; i < 3; i++ {
				if err := mycli.WAClient.SetPassive(context.Background(), false); err != nil {
					log.Warn().Err(err).Int("attempt", i+1).Str("userid", mycli.userID).Msg("Failed to set active mode (passive=false), retrying")
					time.Sleep(time.Duration(i+1) * time.Second)
					continue
				}
				log.Info().Str("userid", mycli.userID).Msg("Re-asserted active mode (passive=false) for message delivery")
				return
			}
			log.Error().Str("userid", mycli.userID).Msg("Could not set active mode after retries; session may not receive messages")
		}()

		// NOTE: a previous fix hydrated groups here via GetJoinedGroups on every
		// Connected event. That was removed: whatsmeow persists LID mappings and
		// redacted phones for EVERY participant of EVERY group on that call, so a
		// server restart (hundreds of sessions reconnecting at once, some with
		// hundreds of groups) hammered Postgres and made startup crawl — and it
		// did not fix message delivery (SetForceActiveDeliveryReceipts is the fix
		// that matters for that).

		if len(mycli.WAClient.Store.PushName) == 0 {
			break
		}
		// Send presence available when connecting to ensure proper sync
		err := mycli.WAClient.SendPresence(context.Background(), types.PresenceAvailable)
		if err != nil {
			log.Warn().Err(err).Msg("Failed to send available presence")
		} else {
			log.Info().Msg("Marked self as available temporarily")
		}

		// After 3 seconds, automatically set to unavailable
		go func() {
			time.Sleep(3 * time.Second)
			err := mycli.WAClient.SendPresence(context.Background(), types.PresenceUnavailable)
			if err != nil {
				log.Warn().Err(err).Msg("Failed to send unavailable presence")
			} else {
				log.Info().Msg("Automatically marked self as unavailable (invisible)")
			}
		}()

		sqlStmt := `UPDATE users SET connected=1 WHERE id=$1`
		_, err = mycli.db.Exec(sqlStmt, mycli.userID)
		if err != nil {
			log.Error().Err(err).Msg(sqlStmt)
			return false
		}
	case *events.PairSuccess:
		log.Info().Str("userid", mycli.userID).Str("token", mycli.token).Str("ID", evt.ID.String()).Str("BusinessName", evt.BusinessName).Str("Platform", evt.Platform).Msg("QR Pair Success")
		jid := evt.ID
		sqlStmt := `UPDATE users SET jid=$1 WHERE id=$2`
		_, err := mycli.db.Exec(sqlStmt, jid, mycli.userID)
		if err != nil {
			log.Error().Err(err).Msg(sqlStmt)
			return false
		}

		myuserinfo, found := userinfocache.Get(mycli.token)
		if !found {
			log.Warn().Msg("No user info cached on pairing?")
		} else {
			txtid = myuserinfo.(Values).Get("Id")
			token := myuserinfo.(Values).Get("Token")
			v := updateUserInfo(myuserinfo, "Jid", fmt.Sprintf("%s", jid))
			userinfocache.Set(token, v, cache.NoExpiration)
			log.Info().Str("jid", jid.String()).Str("userid", txtid).Str("token", token).Msg("User information set")
		}
	case *events.StreamReplaced:
		log.Info().Msg("Received StreamReplaced event")
		return false
	case *events.Message:
		// Channels (newsletters) and status/stories are noise for bot sessions:
		// drop them for ALL sessions before any processing. Returning true still
		// acks them, so they get cleared from the server-side offline queue
		// instead of being redelivered forever.
		if evt.Info.Chat.Server == types.NewsletterServer || evt.Info.Chat == types.StatusBroadcastJID {
			log.Debug().
				Str("userid", mycli.userID).
				Str("chat", evt.Info.Chat.String()).
				Str("messageID", evt.Info.ID).
				Msg("Ignoring channel/status broadcast message")
			return true
		}
		// With -skipoffline, drop the offline backlog the server flushes right
		// after connecting: between Connected and OfflineSyncCompleted, any
		// message whose server timestamp predates the connection is queued
		// history, not a real-time message. Returning true still acks it, so
		// the server marks it delivered and won't re-flush it next reconnect.
		// The 10s slack absorbs clock skew between this host and WhatsApp.
		if *skipOffline && !mycli.offlineSyncDone.Load() {
			if connectedAt := mycli.connectedAt.Load(); connectedAt > 0 && evt.Info.Timestamp.Unix() < connectedAt-10 {
				skipped := mycli.skippedOffline.Add(1)
				if skipped <= 5 || skipped%100 == 0 {
					log.Info().
						Str("userid", mycli.userID).
						Str("messageID", evt.Info.ID).
						Time("messageTimestamp", evt.Info.Timestamp).
						Int64("skippedSoFar", skipped).
						Msg("Skipping offline backlog message (-skipoffline)")
				}
				return true
			}
		}
		// Process message asynchronously to avoid blocking the event handler
		go mycli.processMessageAsync(evt)
		return true
	case *events.AppState:
		log.Info().Str("index", fmt.Sprintf("%+v", evt.Index)).Str("actionValue", fmt.Sprintf("%+v", evt.SyncActionValue)).Msg("App state event received")
		return true
	case *events.OfflineSyncPreview:
		mycli.offlinePreviewAt.Store(time.Now().Unix())
		log.Info().
			Int("message_count", evt.Messages).
			Int("receipt_count", evt.Receipts).
			Int("notification_count", evt.Notifications).
			Int("app_data_change_count", evt.AppDataChanges).
			Str("userid", mycli.userID).
			Msg("Server sent number of events that were missed during downtime")
		return true
	case *events.OfflineSyncCompleted:
		mycli.offlineSyncDone.Store(true)
		mycli.offlinePreviewAt.Store(0)
		skipped := mycli.skippedOffline.Swap(0)
		log.Info().Int("evt_count", evt.Count).Int64("skipped_messages", skipped).Str("userid", mycli.userID).Msg("Offline sync completed")
		return true
	case *events.KeepAliveTimeout:
		log.Warn().Msg("Keepalive timeout from WhatsApp websocket")
		postmap["type"] = "KeepAliveTimeout"
		dowebhook = 1
		mycli.addSessionInfo(postmap)
	case *events.KeepAliveRestored:
		log.Info().Msg("Keepalive restored after timeout")
		postmap["type"] = "KeepAliveRestored"
		dowebhook = 1
		mycli.addSessionInfo(postmap)
	case *events.LoggedOut:
		postmap["type"] = "LoggedOut"
		postmap["reason"] = evt.Reason.String()
		// Add session info (should be available even when logging out)
		mycli.addSessionInfo(postmap)
		log.Info().Str("reason", evt.Reason.String()).Msg("Logged out")

		// Send webhook BEFORE killing the client to ensure delivery
		sendEventWithWebHook(mycli, postmap, "")

		// Update DB
		sqlStmt := `UPDATE users SET connected=0 WHERE id=$1`
		_, err := mycli.db.Exec(sqlStmt, mycli.userID)
		if err != nil {
			log.Error().Err(err).Msg(sqlStmt)
		}

		// Send kill signal after webhook is sent
		if ch, ok := killchannel[mycli.userID]; ok {
			select {
			case ch <- true:
				log.Info().Str("userID", mycli.userID).Msg("Kill signal sent after LoggedOut")
			default:
				log.Warn().Str("userID", mycli.userID).Msg("Kill channel full or closed")
			}
		}
		return false // Don't process webhook again at the end
	case *events.CallOffer:
		log.Info().Str("event", fmt.Sprintf("%+v", evt)).Msg("Got call offer")
	case *events.CallAccept:
		log.Info().Str("event", fmt.Sprintf("%+v", evt)).Msg("Got call accept")
	case *events.CallTerminate:
		log.Info().Str("event", fmt.Sprintf("%+v", evt)).Msg("Got call terminate")
	case *events.CallOfferNotice:
		log.Info().Str("event", fmt.Sprintf("%+v", evt)).Msg("Got call offer notice")
	case *events.CallRelayLatency:
		log.Info().Str("event", fmt.Sprintf("%+v", evt)).Msg("Got call relay latency")
	case *events.Disconnected:
		postmap["type"] = "Disconnected"
		dowebhook = 1
		// Add session info
		mycli.addSessionInfo(postmap)
		log.Info().Str("reason", fmt.Sprintf("%+v", evt)).Msg("Disconnected from Whatsapp")
	case *events.ConnectFailure:
		postmap["type"] = "ConnectFailure"
		dowebhook = 1
		// Add session info
		mycli.addSessionInfo(postmap)
		log.Error().Str("reason", fmt.Sprintf("%+v", evt)).Msg("Failed to connect to Whatsapp")
	case *events.GroupInfo:
		postmap["type"] = "GroupInfo"
		dowebhook = 1
		// Add session info
		mycli.addSessionInfo(postmap)
		log.Info().Str("group", evt.JID.String()).Msg("Group info changed")
	case *events.JoinedGroup:
		postmap["type"] = "JoinedGroup"
		dowebhook = 1
		// Add session info
		mycli.addSessionInfo(postmap)
		log.Info().Str("group", evt.JID.String()).Msg("Joined group")
	default:
		log.Warn().Str("event", fmt.Sprintf("%+v", evt)).Msg("Unhandled event")
		return true
	}

	if dowebhook == 1 {
		sendEventWithWebHook(mycli, postmap, path)
	}

	return true
}
