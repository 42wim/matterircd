package irckit

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/bridge/signal"
	"github.com/42wim/matterircd/bridge/whatsapp"
	"github.com/42wim/matterircd/config"
	"github.com/42wim/matterircd/utils"
	"github.com/sirupsen/logrus"
	"github.com/sorcix/irc"
)

type CommandHandler interface {
	handle(u *User, c *Command, args []string, service string)
}

type Command struct {
	handler   func(u *User, toUser *User, args []string, service string)
	minParams int
	maxParams int
	login     bool
}

func logout(u *User, toUser *User, args []string, service string) {
	if !u.inprogress.CompareAndSwap(false, true) {
		u.MsgUser(toUser, "login or logout in progress. Please wait")
		return
	}
	defer u.inprogress.Store(false)

	br := u.currentBridge()
	if br == nil {
		return
	}

	// logoutFrom logs out of the bridge, doing that here as well would make the
	// second Logout wait for an event loop that already ended.
	_ = u.logoutFrom(br.Protocol())
}

const helpArg = "help"

// matrixReadyTimeout bounds the wait for the initial sync before reporting the verification state.
const matrixReadyTimeout = 2 * time.Minute

//nolint:gocyclo
func loginMatrix(u *User, toUser *User, args []string) {
	if len(args) == 1 && strings.EqualFold(args[0], helpArg) {
		u.respondService(toUser, "need LOGIN <server> <login> <pass> or LOGIN <server> <token>", serviceMatrix)
		return
	}

	defaultServer := u.cfg.Matrix().DefaultServer

	var cred bridge.Credentials

	switch {
	case len(args) == 1 && defaultServer != "":
		cred = bridge.Credentials{Server: defaultServer, Token: args[0]}
	case len(args) == 2 && defaultServer != "" && !strings.HasPrefix(args[0], "http://") && !strings.HasPrefix(args[0], "https://") && !strings.HasPrefix(args[1], "syt_") && !strings.HasPrefix(args[1], "mat_"):
		cred = bridge.Credentials{Server: defaultServer, Login: args[0], Pass: args[1]}
	case len(args) == 2:
		cred = bridge.Credentials{Server: args[0], Token: args[1]}
	case len(args) == 3:
		cred = bridge.Credentials{Server: args[0], Login: args[1], Pass: args[2]}
	default:
		u.respondService(toUser, "need LOGIN <server> <login> <pass> or LOGIN <server> <token>", serviceMatrix)
		return
	}

	if !u.isValidServer(cred.Server, serviceMatrix) {
		u.respondDisallowedServer(toUser, cred.Server, serviceMatrix)
		return
	}

	if !u.inprogress.CompareAndSwap(false, true) {
		u.respondService(toUser, "login or logout in progress. Please wait", serviceMatrix)
		return
	}
	defer u.inprogress.Store(false)

	if br := u.currentBridge(); br != nil && br.Connected() {
		u.respondService(toUser, "already logged in to matrix. Please log out first", serviceMatrix)
		return
	}

	u.setCredentials(cred)

	err := u.loginTo(serviceMatrix)
	if err != nil {
		u.respondServiceRedacted(toUser, err.Error(), serviceMatrix)
		return
	}

	u.finishLogin(toUser, serviceMatrix)

	br := u.currentBridge()

	u.startSyncTask(br, func(ctx context.Context) {
		finishMatrixPostLogin(ctx, u, toUser, br)
	})
}

func finishMatrixPostLogin(ctx context.Context, u *User, toUser *User, br bridge.Bridger) {
	if br == nil || u.currentBridge() != br || ctx.Err() != nil {
		return
	}

	ready, ok := waitMatrixInitialSync(ctx, u, toUser, br)
	if !ok || u.currentBridge() != br || ctx.Err() != nil {
		return
	}

	e, ok := br.(interface{ EncryptionEnabled() bool })
	if !ok || !e.EncryptionEnabled() {
		if u.cfg.Matrix().EncryptionDir != "" {
			u.respondService(toUser, "WARNING: EncryptionDir is set but end-to-end encryption NOT ENABLED - make sure built with -tags=goolm (and EncryptionPickleKey is set)", serviceMatrix)
		}

		return
	}

	reportMatrixEncryptionState(ctx, u, toUser, br, ready)
}

func reportMatrixEncryptionState(ctx context.Context, u *User, toUser *User, br bridge.Bridger, ready bool) {
	state := "this session is unverified"

	if !ready {
		state = "could not determine if this session is verified yet"
	} else if v, ok := br.(interface{ DeviceVerified() (bool, error) }); ok {
		verified, err := v.DeviceVerified()

		if ctx.Err() != nil || u.currentBridge() != br {
			return
		}

		switch {
		case err != nil:
			logger.Warnf("could not determine the verification state of this session: %v", u.redactErrForLog(err))

			state = "could not determine if this session is verified"
		case verified:
			state = ""

			u.respondService(toUser, "end-to-end encryption (e2ee) is enabled (this session is verified)", serviceMatrix)
		}
	}

	if state != "" {
		u.respondService(toUser, "end-to-end encryption (e2ee) is enabled ("+state+")", serviceMatrix)

		if d, ok := br.(interface{ DeviceInfo() (string, string) }); ok {
			deviceID, fingerprint := d.DeviceInfo()
			u.respondService(toUser, "to verify it compare in your other client: device ID "+deviceID+", session key "+fingerprint, serviceMatrix)
			u.respondService(toUser, "or use VERIFY START to verify interactively", serviceMatrix)
		}
	}
}

func waitMatrixInitialSync(ctx context.Context, u *User, toUser *User, br bridge.Bridger) (bool, bool) {
	w, ok := br.(interface {
		WaitReady(ctx context.Context) bool
	})
	if !ok {
		return true, true
	}

	ellipsis := quoteASCIIEllipsis
	if br.FormatterConfig().Unicode {
		ellipsis = "…"
	}

	syncStart := time.Now()

	u.respondService(toUser, fmt.Sprintf("starting initial Matrix sync%s (this could be a while)%s", ellipsis, ellipsis), serviceMatrix)

	waitCtx, cancel := context.WithTimeout(ctx, matrixReadyTimeout)
	ready := w.WaitReady(waitCtx)

	cancel()

	if !ready && ctx.Err() != nil {
		return false, false
	}

	status := "completed"
	if !ready {
		status = "timed out"
	}

	u.respondService(toUser, fmt.Sprintf("initial Matrix sync %s (took %.2fs).", status, time.Since(syncStart).Seconds()), serviceMatrix)

	return ready, true
}

const (
	loginArgToken        = "token"
	loginArgCookie       = "cookie"
	msTeamsLoginUsage    = "usage: LOGIN [work|personal|<tenant>] | LOGIN refresh <refresh_token> [work|personal|<tenant>] | LOGIN token <skypetoken> [chat_service_url]"
	googleChatLoginUsage = "usage: LOGIN [work|personal|<authuser>] | LOGIN cookie <cookie_string_or_json> [work|personal]"
	signalLoginUsage     = "usage: LOGIN <password> [account] (link first with /msg signal link [device_name])"
	signalLinkUsage      = "usage: LINK [device_name]"
	whatsappLoginUsage   = "usage: LOGIN <password> [account] (link first with /msg whatsapp link [device_name] or /msg whatsapp link phone <phone_number> [device_name])"
	whatsappLinkUsage    = "usage: LINK [device_name] | LINK phone <phone_number> [device_name]"
)

func loginMSTeams(u *User, toUser *User, args []string) {
	cred, ok := parseMSTeamsCreds(args)
	loginExperimentalService(u, toUser, serviceMsTeams, "Microsoft Teams", msTeamsLoginUsage, u.cfg.MSTeams().Bridge.Disable, cred, ok)
}

func loginGoogleChat(u *User, toUser *User, args []string) {
	cred, ok := parseGoogleChatCreds(args)
	loginBridgeService(u, toUser, serviceGoogleChat, "Google Chat", googleChatLoginUsage, u.cfg.GoogleChat().Bridge.Disable, cred, ok)
}

func loginSignal(u *User, toUser *User, args []string) {
	if !signal.Enabled() {
		u.respondService(toUser, signal.ErrNotCompiled.Error(), serviceSignal)

		return
	}

	var cred bridge.Credentials

	ok := false

	switch len(args) {
	case 1:
		if !strings.EqualFold(args[0], helpArg) {
			cred.Pass = args[0]
			ok = true
		}
	case 2:
		cred.Pass = args[0]
		cred.Login = args[1]
		ok = true
	}

	loginBridgeService(u, toUser, serviceSignal, "Signal", signalLoginUsage, u.cfg.Signal().Bridge.Disable, cred, ok)
}

func loginWhatsApp(u *User, toUser *User, args []string) {
	var cred bridge.Credentials

	ok := false

	switch len(args) {
	case 1:
		if !strings.EqualFold(args[0], helpArg) {
			cred.Pass = args[0]
			ok = true
		}
	case 2:
		cred.Pass = args[0]
		cred.Login = args[1]
		ok = true
	}

	loginExperimentalService(u, toUser, serviceWhatsApp, "WhatsApp", whatsappLoginUsage, u.cfg.WhatsApp().Bridge.Disable, cred, ok)
}

func linkDevice(u *User, toUser *User, args []string, service string) {
	switch service {
	case serviceSignal:
		linkSignal(u, toUser, args)
	case serviceWhatsApp:
		linkWhatsApp(u, toUser, args)
	default:
		u.respondService(toUser, "LINK is only supported on signal and whatsapp", service)
	}
}

func linkSignal(u *User, toUser *User, args []string) {
	if !signal.Enabled() {
		u.respondService(toUser, signal.ErrNotCompiled.Error(), serviceSignal)

		return
	}

	if u.cfg.Signal().Bridge.Disable {
		u.respondService(toUser, "Signal support is disabled", serviceSignal)

		return
	}

	if len(args) > 1 || (len(args) == 1 && strings.EqualFold(args[0], helpArg)) {
		u.respondService(toUser, signalLinkUsage, serviceSignal)

		return
	}

	if !u.inprogress.CompareAndSwap(false, true) {
		u.respondService(toUser, "login or link already in progress. Please wait", serviceSignal)

		return
	}
	defer u.inprogress.Store(false)

	deviceName := ""
	if len(args) == 1 {
		deviceName = args[0]
	}

	onLinkPrompt := func(uri string) {
		u.sendServerNotice("Link Signal device with URI: "+uri, serviceSignal)
	}

	user, password, err := signal.Link(u.ctx, u.cfg, deviceName, onLinkPrompt)
	if err != nil {
		u.respondServiceRedacted(toUser, err.Error(), serviceSignal)

		return
	}

	u.respondService(toUser, fmt.Sprintf("Signal device linked for %s (%s). Save this login password: %s (use LOGIN <password> [%s])", user.PhoneNumber, user.ACI, password, user.PhoneNumber), serviceSignal)
}

func parseWhatsAppLinkArgs(args []string) (string, string, bool) {
	if len(args) == 1 && strings.EqualFold(args[0], helpArg) {
		return "", "", false
	}

	if len(args) >= 1 && strings.EqualFold(args[0], "phone") {
		if len(args) < 2 || len(args) > 3 {
			return "", "", false
		}

		if len(args) == 3 {
			return args[1], args[2], true
		}

		return args[1], "", true
	}

	if len(args) > 1 {
		return "", "", false
	}

	if len(args) == 1 {
		return "", args[0], true
	}

	return "", "", true
}

func linkWhatsApp(u *User, toUser *User, args []string) {
	if u.cfg.WhatsApp().Bridge.Disable {
		u.respondService(toUser, "WhatsApp support is disabled", serviceWhatsApp)

		return
	}

	phoneNumber, deviceName, ok := parseWhatsAppLinkArgs(args)
	if !ok {
		u.respondService(toUser, whatsappLinkUsage, serviceWhatsApp)

		return
	}

	if !u.inprogress.CompareAndSwap(false, true) {
		u.respondService(toUser, "login or link already in progress. Please wait", serviceWhatsApp)

		return
	}
	defer u.inprogress.Store(false)

	phone, jid, password, err := runWhatsAppLink(u, phoneNumber, deviceName)
	if err != nil {
		u.respondServiceRedacted(toUser, err.Error(), serviceWhatsApp)

		return
	}

	accountHint := phone
	if accountHint == "" {
		accountHint = jid
	}

	u.respondService(toUser, fmt.Sprintf("WhatsApp device linked for %s (%s). Save this login password: %s (use LOGIN <password> [%s])", phone, jid, password, accountHint), serviceWhatsApp)
}

func runWhatsAppLink(u *User, phoneNumber, deviceName string) (string, string, string, error) {
	if phoneNumber != "" {
		onPairCode := func(code string) {
			u.sendServerNotice("WhatsApp pairing code: "+code, serviceWhatsApp)
		}

		waUser, pw, linkErr := whatsapp.LinkWithPhone(u.ctx, u.cfg, phoneNumber, deviceName, onPairCode)
		if linkErr != nil {
			return "", "", "", linkErr
		}

		if waUser != nil {
			return waUser.PhoneNumber, waUser.JID, pw, nil
		}

		return "", "", pw, nil
	}

	onLinkPrompt := func(qr string) {
		u.sendServerNotice("Link WhatsApp device with QR: "+qr, serviceWhatsApp)
	}

	waUser, pw, linkErr := whatsapp.Link(u.ctx, u.cfg, deviceName, onLinkPrompt)
	if linkErr != nil {
		return "", "", "", linkErr
	}

	if waUser != nil {
		return waUser.PhoneNumber, waUser.JID, pw, nil
	}

	return "", "", pw, nil
}

func loginExperimentalService(u *User, toUser *User, service, displayName, usage string, disabled bool, cred bridge.Credentials, ok bool) {
	wMsg := displayName + " support is very much EXPERIMENTAL and a work in progress. Use at your own risk."
	u.respondService(toUser, "WARNING: "+wMsg, service)
	logger.Warn(wMsg)

	loginBridgeService(u, toUser, service, displayName, usage, disabled, cred, ok)
}

func loginBridgeService(u *User, toUser *User, service, displayName, usage string, disabled bool, cred bridge.Credentials, ok bool) {
	if disabled {
		u.respondService(toUser, displayName+" support is disabled", service)

		return
	}

	if !ok {
		u.respondService(toUser, usage, service)

		return
	}

	if cred.Server != "" && !u.isValidServer(cred.Server, service) {
		u.respondDisallowedServer(toUser, cred.Server, service)

		return
	}

	if !u.inprogress.CompareAndSwap(false, true) {
		u.respondService(toUser, "login or logout in progress. Please wait", service)

		return
	}
	defer u.inprogress.Store(false)

	if br := u.currentBridge(); br != nil && br.Connected() {
		u.respondService(toUser, "already logged in to "+service+". Please log out first", service)

		return
	}

	u.setCredentials(cred)

	err := u.loginTo(service)
	if err != nil {
		u.respondServiceRedacted(toUser, err.Error(), service)

		return
	}

	u.finishLogin(toUser, service)
}

func parseMSTeamsCreds(args []string) (bridge.Credentials, bool) {
	var cred bridge.Credentials

	if len(args) == 0 {
		return cred, true
	}

	first := strings.ToLower(strings.TrimSpace(args[0]))
	if first == helpArg {
		return cred, false
	}

	switch first {
	case "refresh", loginArgToken:
		if len(args) < 2 || len(args) > 3 {
			return cred, false
		}

		cred.Login = first
		cred.Token = args[1]

		if len(args) == 3 {
			cred.Server = args[2]
		}

		return cred, true
	default:
		if len(args) == 1 {
			if strings.HasPrefix(args[0], "skypetoken=") {
				cred.Login = loginArgToken
				cred.Token = args[0]

				return cred, true
			}

			cred.Server = args[0]

			return cred, true
		}

		return cred, false
	}
}

func parseGoogleChatCreds(args []string) (bridge.Credentials, bool) {
	var cred bridge.Credentials

	if len(args) == 0 {
		return cred, true
	}

	first := strings.ToLower(strings.TrimSpace(args[0]))
	if first == helpArg {
		return cred, false
	}

	if first == loginArgCookie {
		if len(args) < 2 {
			return cred, false
		}

		rest := args[1:]
		if len(rest) >= 2 {
			last := strings.ToLower(strings.TrimSpace(rest[len(rest)-1]))
			if last == "work" || last == "personal" {
				cred.Server = last
				rest = rest[:len(rest)-1]
			}
		}

		cred.Login = loginArgCookie
		cred.Token = strings.Join(rest, " ")

		return cred, strings.TrimSpace(cred.Token) != ""
	}

	if len(args) == 1 {
		if strings.Contains(args[0], "SID=") || strings.HasPrefix(args[0], "{") || strings.HasPrefix(args[0], "[") {
			cred.Login = loginArgCookie
			cred.Token = args[0]

			return cred, true
		}

		cred.Server = args[0]

		return cred, true
	}

	return cred, false
}

func loginRocketChat(u *User, toUser *User, args []string) {
	if len(args) == 0 || len(args) > 4 || args[0] == helpArg {
		u.respondService(toUser, "need LOGIN <server> <user> <pass> [2fa=<code>] or LOGIN <server> token=<userId>:<authToken>", serviceRocketChat)
		return
	}

	cred, ok := parseRocketChatCreds(u.cfg.RocketChat().DefaultServer, args)
	if !ok {
		u.respondService(toUser, "need LOGIN <server> <user> <pass> [2fa=<code>] or LOGIN <server> token=<userId>:<authToken>", serviceRocketChat)
		return
	}

	if !u.isValidServer(cred.Server, serviceRocketChat) {
		u.respondDisallowedServer(toUser, cred.Server, serviceRocketChat)
		return
	}

	if !u.inprogress.CompareAndSwap(false, true) {
		u.respondService(toUser, "login or logout in progress. Please wait", serviceRocketChat)
		return
	}
	defer u.inprogress.Store(false)

	if br := u.currentBridge(); br != nil && br.Connected() {
		u.respondService(toUser, "already logged in to rocketchat. Please log out first", serviceRocketChat)
		return
	}

	u.setCredentials(cred)

	err := u.loginTo(serviceRocketChat)
	if err != nil {
		u.respondServiceRedacted(toUser, err.Error(), serviceRocketChat)
		return
	}

	u.finishLogin(toUser, serviceRocketChat)
}

func isRocketChatTokenArg(arg string) bool {
	return strings.HasPrefix(arg, "token=") || strings.Contains(arg, ":")
}

func splitRocketChatArgs(args []string) ([]string, string) {
	rest := make([]string, 0, len(args))
	mfa := ""

	for _, arg := range args {
		switch {
		case strings.HasPrefix(arg, "2fa="):
			mfa = strings.TrimPrefix(arg, "2fa=")
		case strings.HasPrefix(arg, "MFAToken="):
			mfa = strings.TrimPrefix(arg, "MFAToken=")
		default:
			rest = append(rest, arg)
		}
	}

	return rest, mfa
}

func parseRocketChatCreds(defaultServer string, args []string) (bridge.Credentials, bool) {
	rest, mfa := splitRocketChatArgs(args)
	cred := bridge.Credentials{MFAToken: mfa}

	switch len(rest) {
	case 1:
		if defaultServer == "" || !isRocketChatTokenArg(rest[0]) {
			return cred, false
		}

		cred.Server = defaultServer
		cred.Token = strings.TrimPrefix(rest[0], "token=")
	case 2:
		switch {
		case strings.HasPrefix(rest[1], "token="):
			cred.Server = rest[0]
			cred.Token = strings.TrimPrefix(rest[1], "token=")
		case defaultServer != "":
			cred.Server = defaultServer
			cred.Login = rest[0]
			cred.Pass = rest[1]
		case isRocketChatTokenArg(rest[1]):
			cred.Server = rest[0]
			cred.Token = rest[1]
		default:
			return cred, false
		}
	case 3:
		cred.Server = rest[0]
		cred.Login = rest[1]
		cred.Pass = rest[2]
	default:
		return cred, false
	}

	return cred, cred.Server != "" && (cred.Token != "" || (cred.Login != "" && cred.Pass != ""))
}

//nolint:funlen,gocognit,gocyclo
func login(u *User, toUser *User, args []string, service string) {
	if u.inprogress.Load() {
		u.respondService(toUser, "login or logout in progress. Please wait", service)
		return
	}

	if service == serviceMatrix {
		loginMatrix(u, toUser, args)

		return
	}

	if service == serviceMsTeams {
		loginMSTeams(u, toUser, args)

		return
	}

	if service == serviceGoogleChat {
		loginGoogleChat(u, toUser, args)

		return
	}

	if service == serviceRocketChat {
		loginRocketChat(u, toUser, args)

		return
	}

	if service == serviceSignal {
		loginSignal(u, toUser, args)

		return
	}

	if service == serviceWhatsApp {
		loginWhatsApp(u, toUser, args)

		return
	}

	if service == serviceMastodon {
		if !u.inprogress.CompareAndSwap(false, true) {
			u.respondService(toUser, "login or logout in progress. Please wait", service)
			return
		}
		defer u.inprogress.Store(false)

		if br := u.currentBridge(); br != nil && br.Connected() {
			u.respondService(toUser, "already logged in to mastodon. Please log out first", service)

			return
		}

		err := u.loginTo(serviceMastodon)
		if err != nil {
			u.respondServiceRedacted(toUser, err.Error(), service)
			return
		}

		u.finishLogin(toUser, service)

		return
	}

	if service == serviceSlack { //nolint:nestif
		if len(args) != 1 && len(args) != 3 && len(args) != 4 {
			u.respondService(toUser, "need LOGIN <team> <login> <pass> [mfatoken] or LOGIN <token>", service)
			return
		}

		var cred bridge.Credentials

		switch len(args) {
		case 1:
			if args[0] == helpArg {
				u.respondService(toUser, "need LOGIN <team> <login> <pass> [mfatoken] or LOGIN <token>", service)
				return
			}

			cred = bridge.Credentials{Token: args[0]}
		case 3:
			cred = bridge.Credentials{
				Team:  args[0],
				Login: args[1],
				Pass:  args[2],
			}
		case 4:
			cred = bridge.Credentials{
				Team:     args[0],
				Login:    args[1],
				Pass:     args[2],
				MFAToken: strings.TrimPrefix(args[3], "MFAToken="),
			}
		}

		if !u.inprogress.CompareAndSwap(false, true) {
			u.respondService(toUser, "login or logout in progress. Please wait", service)
			return
		}
		defer u.inprogress.Store(false)

		if br := u.currentBridge(); br != nil && br.Connected() {
			u.respondService(toUser, "already logged in to slack. Please log out first", service)

			return
		}

		u.setCredentials(cred)

		err := u.loginTo(serviceSlack)
		if err != nil {
			u.respondServiceRedacted(toUser, err.Error(), service)
			return
		}

		u.finishLogin(toUser, service)

		return
	}

	cred := bridge.Credentials{}
	datalen := len(args)

	if len(args) > 1 && strings.Contains(args[len(args)-1], "MFAToken=") {
		MFAToken := strings.Split(args[len(args)-1], "=")
		cred.MFAToken = MFAToken[1]
		datalen--
	}

	teamOrServer := ""

	creds := []*string{&cred.Server, &teamOrServer, &cred.Login, &cred.Pass}
	for argsIdx, credsIdx := datalen, len(creds); argsIdx > 0 && credsIdx > 0; argsIdx-- {
		*creds[credsIdx-1] = args[argsIdx-1]
		creds = creds[:credsIdx-1]
		credsIdx--
	}

	switch {
	// All params provided (server, team, username, & password) so set the team to provided.
	case cred.Server != "":
		cred.Team = teamOrServer
	// Missing both server and team, let's use DefaultServer and DefaultTeam.
	case teamOrServer == "" && u.cfg.Mattermost().DefaultServer != "" && u.cfg.Mattermost().DefaultTeam != "":
		cred.Server = u.cfg.Mattermost().DefaultServer
		cred.Team = u.cfg.Mattermost().DefaultTeam
	// Missing server, let's use DefaultServer.
	case u.cfg.Mattermost().DefaultServer != "":
		cred.Server = u.cfg.Mattermost().DefaultServer
		cred.Team = teamOrServer
	// Missing team, let's use DefaultTeam.
	case u.cfg.Mattermost().DefaultTeam != "":
		cred.Server = teamOrServer
		cred.Team = u.cfg.Mattermost().DefaultTeam
	default:
		cred.Server = teamOrServer
	}

	if logger.Logger.IsLevelEnabled(logrus.TraceLevel) {
		logger.Tracef("args_len: %d", len(args))

		level := u.redactLogLevel()
		logger.Tracef("team: %s", u.redactLoginFieldForLog(level, cred.Team, false))
		logger.Tracef("server: %s", u.redactLoginFieldForLog(level, cred.Server, true))
	}

	if cred.MFAToken != "" {
		logger.Debug("found MFAToken")
	}

	switch {
	// Both server and team missing
	case cred.Team == "" && cred.Server == "":
		u.respondService(toUser, "need LOGIN <server> <team> <login> <pass>", service)
		u.respondService(toUser, "when using a personal token replace <pass> with token=<yourtoken>", service)
		u.respondService(toUser, "when using a mfa token use LOGIN <server> <team> <login> <pass> MFAToken=<yourmfatoken>", service)

		return
	// server missing
	case cred.Server == "":
		u.respondService(toUser, "need LOGIN <server> <login> <pass>", service)
		u.respondService(toUser, "when using a personal token replace <pass> with token=<yourtoken>", service)
		u.respondService(toUser, "when using a mfa token use LOGIN <server> <login> <pass> MFAToken=<yourmfatoken>", service)

		return
	// team missing
	case cred.Team == "":
		u.respondService(toUser, "need LOGIN <team> <login> <pass>", service)
		u.respondService(toUser, "when using a personal token replace <pass> with token=<yourtoken>", service)
		u.respondService(toUser, "when using a mfa token use LOGIN <team> <login> <pass> MFAToken=<yourmfatoken>", service)

		return
	// login/username or password/token missing
	case cred.Login == "" || cred.Pass == "":
		u.respondService(toUser, "need LOGIN <login> <pass>", service)
		u.respondService(toUser, "when using a personal token replace <pass> with token=<yourtoken>", service)
		u.respondService(toUser, "when using a mfa token use LOGIN <login> <pass> MFAToken=<yourmfatoken>", service)

		return
	}

	if !u.isValidServer(cred.Server, service) {
		u.respondDisallowedServer(toUser, cred.Server, service)
		return
	}

	if !u.inprogress.CompareAndSwap(false, true) {
		u.respondService(toUser, "login or logout in progress. Please wait", service)
		return
	}
	defer u.inprogress.Store(false)

	if br := u.currentBridge(); br != nil && br.Connected() {
		u.respondService(toUser, "already logged in to mattermost. Please log out first", service)

		return
	}

	u.setCredentials(cred)

	err := u.loginTo(serviceMattermost)
	if err != nil {
		u.respondServiceRedacted(toUser, err.Error(), service)
		return
	}

	u.finishLogin(toUser, service)
}

func bridgeTeamID(br bridge.Bridger) string {
	if br == nil {
		return ""
	}

	if me := br.GetMe(); me != nil {
		return me.TeamID
	}

	return ""
}

func ensureReplayChannelJoined(ctx context.Context, u *User, br bridge.Bridger, toUser *User, brchannel *bridge.ChannelInfo, channelName string) bool {
	if br.IsDMChannelName(brchannel.Name) || u.hasJoinedChannel(brchannel.ID) {
		return true
	}

	if !br.IsChannelMember(brchannel.ID) {
		u.MsgUser(toUser, "not a member of "+channelName)
		return false
	}

	err := u.syncChannelFor(ctx, br, brchannel.ID, "#"+channelName)
	if u.isSessionStale(br, ctx) {
		return false
	}

	if err != nil || !u.hasJoinedChannel(brchannel.ID) {
		u.MsgUser(toUser, "failed to join "+channelName)
		return false
	}

	return true
}

func parseReplayDurationArg(durArg string, maxReplay time.Duration) (int64, string, bool) {
	d, err := utils.ParseDuration(durArg)
	if err != nil || d <= 0 {
		return 0, "", false
	}

	if d > maxReplay {
		d = maxReplay
	}

	return time.Now().Add(-d).UnixMilli(), fmt.Sprintf("user requested: %s", durArg), true
}

//nolint:funlen
func replay(u *User, toUser *User, args []string, service string) {
	if !isChatService(service) {
		u.MsgUser(toUser, "not implemented")
		return
	}

	if len(args) == 0 || len(args) > 2 {
		u.MsgUser(toUser, "need REPLAY (#<channel>) [duration]")
		u.MsgUser(toUser, "e.g. REPLAY #bugs 24h (or 7d, 2w)")

		return
	}

	br := u.currentBridge()
	if br == nil {
		return
	}

	ctx := u.sessionContext()
	channelName := strings.TrimPrefix(args[0], "#")
	channelTeamID := bridgeTeamID(br)

	maxReplay := u.sharedCfgFor(br).MaxReplayDuration
	if maxReplay == 0 {
		maxReplay = 31 * 24 * time.Hour
	}

	var (
		since    int64
		logSince string
	)

	// Parse optional duration argument
	if len(args) >= 2 {
		var ok bool

		since, logSince, ok = parseReplayDurationArg(args[1], maxReplay)
		if !ok {
			u.MsgUser(toUser, "invalid duration format. e.g. 30m, 24h, 7d, 2w")
			return
		}
	}

	channelID := resolveReplayChannelID(ctx, u, br, args[0], channelName, channelTeamID)
	if u.isSessionStale(br, ctx) {
		return
	}

	brchannel, err := br.GetChannel(ctx, channelID)
	if u.isSessionStale(br, ctx) {
		return
	}

	if err != nil || brchannel == nil {
		u.MsgUser(toUser, channelName+" not found")
		return
	}

	if !ensureReplayChannelJoined(ctx, u, br, toUser, brchannel, channelName) {
		return
	}

	// If no custom duration was provided, fall back to our configured strategy
	if since == 0 {
		replayCutoff := time.Now().Add(-maxReplay).UnixMilli()
		since, logSince, _ = u.getChannelSinceFor(ctx, br, brchannel, replayCutoff)

		if u.isSessionStale(br, ctx) {
			return
		}
	}

	u.replayHistoryFor(ctx, br, brchannel, since, logSince)
}

func resolveReplayChannelID(ctx context.Context, u *User, br bridge.Bridger, rawTarget, channelName, teamID string) string {
	channelID := br.GetChannelID(ctx, channelName, teamID)
	if channelID != "" || strings.HasPrefix(rawTarget, "#") {
		return channelID
	}

	if replayUser, exists := u.Srv.HasUser(channelName); exists && (replayUser.Ghost || replayUser == u) && !isServiceUser(replayUser) {
		dmName := br.GetDMChannelName(u.getUser(), replayUser.getUser())

		return br.GetChannelID(ctx, dmName, teamID)
	}

	return ""
}

type postURLFormatter interface {
	PostURL(ctx context.Context, postID string, events []*bridge.Event) string
}

func resolveServicePostID(u *User, service, raw string) (string, string, error) {
	postlistURL := ""

	if service == serviceMattermost {
		cred := u.getCredentials()
		proto := "https"

		if u.cfg.Mattermost().Insecure {
			proto = "http"
		}

		postlistURL = proto + "://" + cred.Server + "/" + cred.Team + "/pl/"
		if cred.Server != "" && strings.HasPrefix(strings.ToLower(raw), strings.ToLower(postlistURL)) {
			raw = raw[len(postlistURL):]
		}
	}

	postID, err := resolveBridgePostID(u, "", strings.TrimPrefix(raw, "@@"))

	return postID, postlistURL, err
}

//nolint:funlen,gocognit,gocyclo
func details(u *User, toUser *User, args []string, service string) {
	if !isChatService(service) {
		u.MsgUser(toUser, "not implemented")
		return
	}

	if len(args) != 1 {
		u.MsgUser(toUser, "need DETAILS <post/thread ID>")
		u.MsgUser(toUser, "e.g. DETAILS zhqrffbxupgepj1yquxaftfk4a")

		return
	}

	postID, postlistURL, ambErr := resolveServicePostID(u, service, args[0])
	if ambErr != nil {
		u.MsgUser(toUser, ambErr.Error())
		return
	}

	if postID == "" {
		if service == serviceMattermost {
			u.MsgUser(toUser, "need DETAILS <post/thread ID>")
			u.MsgUser(toUser, "e.g. DETAILS zhqrffbxupgepj1yquxaftfk4a")

			return
		}

		u.MsgUser(toUser, "need DETAILS <event ID>")

		switch service {
		case serviceMatrix:
			u.MsgUser(toUser, "e.g. DETAILS abc123...")
		case serviceMsTeams, serviceSignal, serviceWhatsApp:
			u.MsgUser(toUser, "e.g. DETAILS 0123456789abcdef")
		case serviceGoogleChat:
			u.MsgUser(toUser, "e.g. DETAILS AbC123_-xYz")
		case serviceRocketChat:
			u.MsgUser(toUser, "e.g. DETAILS f6TRc4aouCzgCxKFb")
		default:
			u.MsgUser(toUser, "e.g. DETAILS 0123456789abcdefghijklmnopqrstuv...")
		}

		return
	}

	br := u.currentBridge()
	if br == nil {
		return
	}

	ctx := u.sessionContext()

	events := br.GetPostThread(ctx, postID)
	if u.isSessionStale(br, ctx) {
		return
	}

	if len(events) == 0 {
		u.MsgUser(toUser, "post not found")
		return
	}

	header := postlistURL + postID
	if formatter, ok := br.(postURLFormatter); ok {
		if postURL := formatter.PostURL(ctx, postID, events); postURL != "" {
			header = postURL
		}

		if u.isSessionStale(br, ctx) {
			return
		}
	}

	prefix := "\x0312|\x0f "
	u.MsgUser(toUser, prefix+header)

	fc := br.FormatterConfig()
	blockQuoteChar, codeBlockPrefix := u.getMarkdownBlockCodePrefixFor(br)

	opts := utils.ProcessMessageOpts{
		DisableEmoji:       fc.DisableEmoji,
		CustomEmoji:        fc.CustomEmoji,
		DisableMarkdown:    fc.DisableMarkdown,
		SyntaxHighlighting: fc.SyntaxHighlighting,
		CodeBlockPrefix:    codeBlockPrefix,
		CodeBlockSeparator: fc.CodeBlockSeparator,
		BlockquoteChar:     blockQuoteChar,
		InlineCodeChar:     fc.MarkdownInlineCode,
		LinkText:           fc.MarkdownLinkText,
		LinkURL:            fc.MarkdownLinkURL,
		Unicode:            fc.Unicode,
		PreserveNewLines:   fc.PreserveNewLines,
	}

	for _, event := range events {
		if u.isSessionStale(br, ctx) {
			return
		}

		var (
			createAt            int64
			text, nick, channel string
			files               []*bridge.File
		)

		switch e := event.Data.(type) {
		case *bridge.ChannelMessageEvent:
			createAt, text, nick, channel, files = e.CreateAt, e.Text, u.sanitizeUserNick(e.Sender), br.GetChannelName(ctx, e.ChannelID), e.Files
		case *bridge.DirectMessageEvent:
			createAt, text, nick, channel, files = e.CreateAt, e.Text, u.sanitizeUserNick(e.Sender), br.GetChannelName(ctx, e.ChannelID), e.Files
		default:
			continue
		}

		if u.isSessionStale(br, ctx) {
			return
		}

		ts := time.Unix(0, createAt*int64(time.Millisecond)).Format("2006-01-02 15:04:05")
		u.MsgUser(toUser, prefix+"["+ts+"] <"+nick+"> in "+channel)

		if text != "" {
			textToProcess := utils.WrapMessage(text, u.maxLineLength())

			utils.ProcessMessageText(textToProcess, opts, func(line string) {
				// Visually translate actions for the details view
				if strings.HasPrefix(line, "\x01ACTION ") && strings.HasSuffix(line, "\x01") {
					line = "* " + nick + " " + line[8:len(line)-1]
				}

				u.MsgUser(toUser, prefix+"  "+line)
			})
		}

		for _, f := range files {
			if f == nil {
				continue
			}

			u.MsgUser(toUser, prefix+"  "+formatFileDownloadMessage(f, fc))
		}
	}
}

func isChatService(service string) bool {
	return service == serviceMattermost || service == serviceMatrix || service == serviceSlack || service == serviceMsTeams || service == serviceGoogleChat || service == serviceRocketChat || service == serviceSignal || service == serviceWhatsApp
}

func compileSearchRegexes(args []string) []*regexp.Regexp {
	if len(args) == 0 {
		return nil
	}

	regexes := make([]*regexp.Regexp, 0, len(args))
	for _, term := range args {
		regexes = append(regexes, regexp.MustCompile(`(?i)(`+regexp.QuoteMeta(term)+`)`))
	}

	return regexes
}

func search(u *User, toUser *User, args []string, service string) {
	if !isChatService(service) {
		u.MsgUser(toUser, "not implemented")
		return
	}

	limit := 0

	if len(args) > 1 {
		val, err := strconv.Atoi(args[0])
		if err == nil {
			limit = val
			args = args[1:]
		}
	}

	if len(args) == 0 || args[0] == helpArg {
		u.MsgUser(toUser, "need SEARCH <limit> <text>")
		u.MsgUser(toUser, "e.g. SEARCH 10 matterircd")

		return
	}

	br := u.currentBridge()
	if br == nil {
		return
	}

	ctx := u.sessionContext()
	searchStr := strings.Join(args, " ")

	events := br.SearchPosts(ctx, searchStr)
	if u.isSessionStale(br, ctx) {
		return
	}

	if len(events) == 0 {
		u.MsgUser(toUser, "no results")
		return
	}

	if limit > 0 && limit < len(events) {
		if service == serviceMatrix {
			// Matrix returns the best match first.
			events = events[:limit]
		} else {
			events = events[len(events)-limit:]
		}
	}

	searchRegexes := compileSearchRegexes(args)

	for _, event := range events {
		if u.isSessionStale(br, ctx) {
			return
		}

		dispatchHistoricalEvent(ctx, u, br, toUser, event, "", searchRegexes, false)
	}
}

func searchUsers(u *User, toUser *User, args []string, service string) {
	if !isChatService(service) {
		u.MsgUser(toUser, "not implemented")
		return
	}

	query := strings.TrimSpace(strings.Join(args, " "))
	if query == "" || strings.EqualFold(query, helpArg) {
		u.MsgUser(toUser, "need SEARCHUSERS <query>")
		u.MsgUser(toUser, "e.g. SEARCHUSERS alice")

		return
	}

	br := u.currentBridge()
	if br == nil {
		return
	}

	ctx := u.sessionContext()

	users, err := br.SearchUsers(ctx, query)
	if u.isSessionStale(br, ctx) {
		return
	}

	if err != nil {
		u.MsgUser(toUser, "Error: "+err.Error())
		return
	}

	for _, user := range users {
		if user == nil {
			continue
		}

		fullName := strings.TrimSpace(user.FirstName + " " + user.LastName)
		if fullName != "" {
			u.MsgUser(toUser, user.Nick+" ("+fullName+")")
		} else {
			u.MsgUser(toUser, user.Nick)
		}
	}
}

func getChannelTargetName(ctx context.Context, u *User, br bridge.Bridger, channelID string) string {
	channelName := br.GetChannelName(ctx, channelID)

	if br.IsDMChannelName(channelName) {
		if dmUser := br.GetDMUser(ctx, channelName); dmUser != nil && dmUser.Nick != "" {
			return u.sanitizeNick(dmUser.Nick)
		}
	}

	return channelName
}

func part(u *User, toUser *User, args []string, service string) {
	if len(args) != 1 {
		u.MsgUser(toUser, "need PART #<channel>")
		u.MsgUser(toUser, "e.g. PART #bugs")

		return
	}

	br := u.currentBridge()
	if br == nil {
		return
	}

	ctx := u.sessionContext()
	channelName := strings.TrimPrefix(args[0], "#")
	channelTeamID := bridgeTeamID(br)

	channelID := br.GetChannelID(ctx, channelName, channelTeamID)
	if u.isSessionStale(br, ctx) {
		return
	}

	if channelID == "" {
		u.MsgUser(toUser, fmt.Sprintf("could not part/leave %s", args[0]))
		return
	}

	err := br.Part(ctx, channelID)
	if u.isSessionStale(br, ctx) {
		return
	}

	if err != nil {
		u.MsgUser(toUser, fmt.Sprintf("could not part/leave %s", args[0]))
	}
}

func resolvePermalinkChannel(ctx context.Context, u *User, br bridge.Bridger, arg string) (string, string, bool) {
	if strings.HasPrefix(arg, "#") {
		if ch, ok := u.Srv.HasChannel(arg); ok {
			return ch.ID(), "", true
		}

		channelID := br.GetChannelID(ctx, strings.TrimPrefix(arg, "#"), bridgeTeamID(br))

		return channelID, "", channelID != ""
	}

	nick := strings.TrimPrefix(arg, "@")
	if dmUser, exists := u.Srv.HasUser(nick); exists && (dmUser.Ghost || dmUser == u) && !isServiceUser(dmUser) {
		dmUserID := dmUser.getUser()

		dmChannelID := br.GetDMChannelID(ctx, dmUserID)
		if dmChannelID == "" {
			dmName := br.GetDMChannelName(u.getUser(), dmUserID)
			dmChannelID = br.GetChannelID(ctx, dmName, bridgeTeamID(br))
		}

		return dmChannelID, dmUserID, dmChannelID != ""
	}

	return "", "", false
}

func formatPermalinkURL(ctx context.Context, br bridge.Bridger, channelID, postID, parentID string) string {
	formatter, ok := br.(postURLFormatter)
	if !ok || postID == "" {
		return ""
	}

	var hintEvents []*bridge.Event
	if channelID != "" || parentID != "" {
		hintEvents = []*bridge.Event{{
			Data: &bridge.ChannelMessageEvent{ChannelID: channelID, MessageID: parentID},
		}}
	}

	return formatter.PostURL(ctx, postID, hintEvents)
}

func sendThreadPermalinkReply(ctx context.Context, u, toUser *User, br bridge.Bridger, channelID, msgID, parentID string) {
	threadURL := formatPermalinkURL(ctx, br, channelID, parentID, "")
	if u.isSessionStale(br, ctx) {
		return
	}

	msgURL := formatPermalinkURL(ctx, br, channelID, msgID, parentID)
	if u.isSessionStale(br, ctx) {
		return
	}

	switch {
	case threadURL != "" && msgURL != "" && threadURL != msgURL:
		u.MsgUser(toUser, "Thread: "+threadURL)
		u.MsgUser(toUser, "Message: "+msgURL)
	case msgURL != "":
		u.MsgUser(toUser, msgURL)
	case threadURL != "":
		u.MsgUser(toUser, threadURL)
	default:
		u.MsgUser(toUser, "permalink not found")
	}
}

func sendPermalinkReply(ctx context.Context, u, toUser *User, br bridge.Bridger, channelID, msgID, parentID string) {
	if parentID != "" && parentID != msgID {
		sendThreadPermalinkReply(ctx, u, toUser, br, channelID, msgID, parentID)
		return
	}

	msgURL := formatPermalinkURL(ctx, br, channelID, msgID, "")
	if u.isSessionStale(br, ctx) {
		return
	}

	if msgURL != "" {
		u.MsgUser(toUser, msgURL)

		return
	}

	u.MsgUser(toUser, "permalink not found")
}

func permalinkForChannelLatest(ctx context.Context, u, toUser *User, br bridge.Bridger, target, channelID string) {
	events := br.GetPosts(ctx, channelID, 1)
	if u.isSessionStale(br, ctx) {
		return
	}

	for _, event := range slices.Backward(events) {
		switch e := event.Data.(type) {
		case *bridge.ChannelMessageEvent:
			if e.MessageID != "" {
				sendPermalinkReply(ctx, u, toUser, br, channelID, e.MessageID, e.ParentID)
				return
			}
		case *bridge.DirectMessageEvent:
			if e.MessageID != "" {
				sendPermalinkReply(ctx, u, toUser, br, channelID, e.MessageID, e.ParentID)
				return
			}
		}
	}

	u.MsgUser(toUser, "no messages found for "+target)
}

func permalinkForChannelID(ctx context.Context, u, toUser *User, br bridge.Bridger, target, channelID, dmUserID, rawArg string) {
	rawID := strings.TrimPrefix(strings.TrimSpace(rawArg), "@@")

	if rawID == "!!" {
		lookupKey := channelID
		if dmUserID != "" {
			lookupKey = dmUserID
		}

		u.msgLastMutex.RLock()
		last, ok := u.msgLast[lookupKey]
		u.msgLastMutex.RUnlock()

		if !ok || last[0] == "" {
			u.MsgUser(toUser, "no recent message sent in "+target)
			return
		}

		sendPermalinkReply(ctx, u, toUser, br, channelID, last[0], last[1])

		return
	}

	postID, ambErr := u.resolveShortID(channelID, rawID)
	if ambErr != nil {
		u.MsgUser(toUser, ambErr.Error())
		return
	}

	if postID == "" && dmUserID != "" {
		postID, ambErr = u.resolveShortID(dmUserID, rawID)
		if ambErr != nil {
			u.MsgUser(toUser, ambErr.Error())
			return
		}
	}

	if postID == "" {
		if resolver, ok := br.(interface {
			ResolvePostID(channelID, rawID string) string
		}); ok {
			postID = resolver.ResolvePostID(channelID, rawID)
		} else {
			postID = br.NormalizePostID(rawID)
		}
	}

	if postID == "" {
		u.MsgUser(toUser, "invalid post/thread ID: "+rawArg)
		return
	}

	sendPermalinkReply(ctx, u, toUser, br, channelID, postID, "")
}

func permalinkForLastSent(ctx context.Context, u, toUser *User, br bridge.Bridger) {
	msgID, parentID, targetID := u.getLastSent()
	if msgID == "" {
		u.MsgUser(toUser, "no recent message found")
		return
	}

	channelID := targetID
	if dmChanID := br.GetDMChannelID(ctx, targetID); dmChanID != "" {
		channelID = dmChanID
	}

	if u.isSessionStale(br, ctx) {
		return
	}

	sendPermalinkReply(ctx, u, toUser, br, channelID, msgID, parentID)
}

func permalinkForSingleArg(ctx context.Context, u, toUser *User, br bridge.Bridger, arg string) {
	channelID, _, ok := resolvePermalinkChannel(ctx, u, br, arg)
	if u.isSessionStale(br, ctx) {
		return
	}

	if ok {
		permalinkForChannelLatest(ctx, u, toUser, br, arg, channelID)
		return
	}

	if strings.HasPrefix(arg, "#") {
		u.MsgUser(toUser, arg+" not found")
		return
	}

	postID, ambErr := resolveBridgePostID(u, "", strings.TrimPrefix(strings.TrimSpace(arg), "@@"))
	if ambErr != nil {
		u.MsgUser(toUser, ambErr.Error())
		return
	}

	if postID == "" {
		u.MsgUser(toUser, "invalid post/thread ID: "+arg)
		return
	}

	sendPermalinkReply(ctx, u, toUser, br, "", postID, "")
}

func permalink(u *User, toUser *User, args []string, service string) {
	if !isChatService(service) {
		u.MsgUser(toUser, "not implemented")
		return
	}

	br := u.currentBridge()
	if br == nil {
		return
	}

	ctx := u.sessionContext()

	if len(args) == 0 || (len(args) == 1 && strings.TrimPrefix(strings.TrimSpace(args[0]), "@@") == "!!") {
		permalinkForLastSent(ctx, u, toUser, br)
		return
	}

	if len(args) > 2 || strings.EqualFold(args[0], helpArg) {
		u.MsgUser(toUser, "need PERMALINK [<#channel>|<user>|<post/thread ID>|!!] [post/thread ID|!!]")
		u.MsgUser(toUser, "e.g. PERMALINK #bugs, PERMALINK alice, PERMALINK @@<id>, PERMALINK !!")

		return
	}

	if len(args) == 2 {
		channelID, dmUserID, ok := resolvePermalinkChannel(ctx, u, br, args[0])
		if u.isSessionStale(br, ctx) {
			return
		}

		if !ok {
			u.MsgUser(toUser, args[0]+" not found")
			return
		}

		permalinkForChannelID(ctx, u, toUser, br, args[0], channelID, dmUserID, args[1])

		return
	}

	permalinkForSingleArg(ctx, u, toUser, br, args[0])
}

func resolvePingTransport(service string, args []string) (string, string, string) {
	const (
		protoHTTP = "http"
		protoWS   = "ws"
		labelHTTP = "HTTP REST"
		labelWS   = "WebSocket"
	)

	req := ""

	if len(args) > 0 {
		switch strings.ToLower(strings.TrimSpace(args[0])) {
		case protoHTTP, "rest":
			req = protoHTTP
		case protoWS, "websocket":
			req = protoWS
		default:
			return "", "", "usage: PING [http|ws]"
		}
	}

	switch service {
	case serviceWhatsApp:
		if req == protoHTTP {
			return "", "", "HTTP REST PING is not supported on whatsapp; use PING or PING ws"
		}

		return protoWS, labelWS, ""
	case serviceMattermost, serviceSlack, serviceMsTeams, serviceGoogleChat, serviceRocketChat, serviceSignal:
		if req == protoWS {
			return protoWS, labelWS, ""
		}

		return protoHTTP, labelHTTP, ""
	default:
		if req == protoWS {
			return "", "", fmt.Sprintf("WebSocket PING is not supported on %s; use PING or PING http", service)
		}

		return protoHTTP, labelHTTP, ""
	}
}

func ping(u *User, toUser *User, args []string, service string) {
	br := u.currentBridge()
	if br == nil {
		return
	}

	proto, label, errMsg := resolvePingTransport(service, args)
	if errMsg != "" {
		u.MsgUser(toUser, errMsg)

		return
	}

	sessionCtx := u.sessionContext()

	pingCtx, cancel := context.WithTimeout(sessionCtx, 5*time.Second)
	defer cancel()

	start := time.Now()

	err := br.Ping(pingCtx, proto)
	if u.currentBridge() != br || u.isSessionStopping() {
		return
	}

	if err != nil {
		u.MsgUser(toUser, fmt.Sprintf("%s PING failed: %v", label, err))

		return
	}

	duration := time.Since(start).Round(time.Millisecond)

	u.MsgUser(toUser, fmt.Sprintf("PONG (%s): status=OK, latency=%s", label, duration))
}

const defaultScrollbackLimit = 60

func parseScrollbackArgs(args []string) (string, int, bool, bool) {
	var reqServerTime bool

	filtered := make([]string, 0, len(args))

	for i, arg := range args {
		if i > 0 && (strings.EqualFold(arg, "server-time") || strings.EqualFold(arg, "--server-time")) {
			reqServerTime = true
			continue
		}

		filtered = append(filtered, arg)
	}

	if len(filtered) == 0 || len(filtered) > 2 {
		return "", 0, false, false
	}

	limit := 0

	if len(filtered) == 2 {
		var err error

		limit, err = strconv.Atoi(filtered[1])
		if err != nil || limit <= 0 {
			return "", 0, false, false
		}
	}

	return filtered[0], limit, reqServerTime, true
}

//nolint:funlen,gocognit,gocyclo,cyclop
func scrollback(u *User, toUser *User, args []string, service string) {
	if !isChatService(service) {
		u.MsgUser(toUser, "not implemented")
		return
	}

	search, limit, reqServerTime, ok := parseScrollbackArgs(args)
	if !ok {
		u.MsgUser(toUser, "need SCROLLBACK (#<channel>|<user>|<post/thread ID>) [lines] [server-time]")
		u.MsgUser(toUser, "e.g. SCROLLBACK #bugs 10, SCROLLBACK @@nkrtrp6ym... server-time")

		return
	}

	br := u.currentBridge()
	if br == nil {
		return
	}

	ctx := u.sessionContext()

	var channelID, searchPostID, dmTargetCtx string

	scrollbackUser, exists := u.Srv.HasUser(search)

	switch {
	case strings.HasPrefix(search, "#"):
		channelName := strings.TrimPrefix(search, "#")
		channelID = br.GetChannelID(ctx, channelName, bridgeTeamID(br))
	case exists && (scrollbackUser.Ghost || scrollbackUser == u) && !isServiceUser(scrollbackUser):
		dmTargetCtx = search
		dmName := br.GetDMChannelName(u.getUser(), scrollbackUser.getUser())
		channelID = br.GetChannelID(ctx, dmName, bridgeTeamID(br))
	default:
		var ambErr error

		searchPostID, _, ambErr = resolveServicePostID(u, service, search)
		if ambErr != nil {
			u.MsgUser(toUser, ambErr.Error())
			return
		}

		if searchPostID == "" {
			if service == serviceMatrix {
				u.MsgUser(toUser, "need SCROLLBACK (#<room>|<user>|<event ID>) [lines] [server-time]")
			} else {
				u.MsgUser(toUser, "need SCROLLBACK (#<channel>|<user>|<post/thread ID>) [lines] [server-time]")

				if service == serviceMattermost {
					u.MsgUser(toUser, "e.g. SCROLLBACK #bugs 10 (show last 10 lines from #bugs)")
				}
			}

			return
		}
	}

	if u.isSessionStale(br, ctx) {
		return
	}

	if searchPostID == "" && channelID != "" && !u.sharedCfgFor(br).CollapseScrollback && strings.HasPrefix(search, "#") {
		ch, joined := u.Srv.HasChannel(search)
		if !joined || !ch.HasUser(u) {
			ch, joined = u.Srv.HasChannel(channelID)
		}

		if !joined || !ch.HasUser(u) {
			u.MsgUser(toUser, fmt.Sprintf("not joined to %s (join %s or enable CollapseScrollback to view scrollback)", search, search))
			return
		}
	}

	var events []*bridge.Event
	if searchPostID != "" {
		events = br.GetPostThread(ctx, searchPostID)
	} else {
		fetchLimit := limit
		if fetchLimit == 0 {
			fetchLimit = defaultScrollbackLimit
		}

		events = br.GetPosts(ctx, channelID, fetchLimit)
	}

	if u.isSessionStale(br, ctx) {
		return
	}

	if len(events) == 0 {
		u.MsgUser(toUser, "no results")
		return
	}

	if limit > 0 && limit < len(events) {
		events = events[len(events)-limit:]
	}

	for _, event := range events {
		if u.isSessionStale(br, ctx) {
			return
		}

		dispatchHistoricalEvent(ctx, u, br, toUser, event, dmTargetCtx, nil, reqServerTime)
	}

	if u.isSessionStale(br, ctx) {
		return
	}

	if !u.sharedCfgFor(br).CollapseScrollback {
		u.MsgUser(toUser, fmt.Sprintf("scrollback results shown in \x1d%s\x1d", search))
	}
}

// Unified dispatcher for handling formatted search and scrollback payloads
//
//nolint:funlen,gocognit,gocyclo,unparam
func dispatchHistoricalEvent(ctx context.Context, u *User, br bridge.Bridger, toUser *User, event *bridge.Event, searchCtx string, searchRegexes []*regexp.Regexp, reqServerTime bool) {
	if event == nil {
		return
	}

	var (
		createAt                               int64
		text, nick, msgID, parentID, channelID string
		files                                  []*bridge.File
	)

	switch e := event.Data.(type) {
	case *bridge.ChannelMessageEvent:
		createAt, text, nick, msgID, parentID, files, channelID = e.CreateAt, e.Text, u.sanitizeUserNick(e.Sender), e.MessageID, e.ParentID, e.Files, e.ChannelID

		if e.Sender != nil && e.Sender.Me {
			nick = u.getNick()
		}
	case *bridge.DirectMessageEvent:
		createAt, text, nick, msgID, parentID, files, channelID = e.CreateAt, e.Text, u.sanitizeUserNick(e.Sender), e.MessageID, e.ParentID, e.Files, e.ChannelID

		// The IRC nick can differ from the account's, own messages must route as ours.
		if e.Sender != nil && e.Sender.Me {
			nick = u.getNick()
		}
	case *bridge.ChannelAddEvent:
		createAt, text, nick, channelID = e.CreateAt, e.Text, systemUser, e.ChannelID
	case *bridge.ChannelRemoveEvent:
		createAt, text, nick, channelID = e.CreateAt, e.Text, systemUser, e.ChannelID
	default:
		return
	}

	channelName := getChannelTargetName(ctx, u, br, channelID)
	if u.isSessionStale(br, ctx) {
		return
	}

	var scrollbackUser *User

	if searchCtx != "" {
		if candidate, ok := u.Srv.HasUser(searchCtx); ok && (candidate.Ghost || candidate == u) && !isServiceUser(candidate) {
			scrollbackUser = candidate
		}
	}

	hasServerTime := reqServerTime && u.HasCapability("server-time")

	var timeTag, tsStr string

	if hasServerTime {
		timeTag = "@time=" + time.UnixMilli(createAt).UTC().Format("2006-01-02T15:04:05.000Z")
	} else {
		tsStr = time.UnixMilli(createAt).Format("2006-01-02 15:04")
	}

	fc := br.FormatterConfig()
	brCfg := br.BridgeConfig()
	blockQuoteChar, codeBlockPrefix := u.getMarkdownBlockCodePrefixFor(br)

	opts := utils.ProcessMessageOpts{
		DisableEmoji:       fc.DisableEmoji,
		CustomEmoji:        fc.CustomEmoji,
		DisableMarkdown:    fc.DisableMarkdown,
		SyntaxHighlighting: fc.SyntaxHighlighting,
		CodeBlockPrefix:    codeBlockPrefix,
		CodeBlockSeparator: fc.CodeBlockSeparator,
		BlockquoteChar:     blockQuoteChar,
		InlineCodeChar:     fc.MarkdownInlineCode,
		LinkText:           fc.MarkdownLinkText,
		LinkURL:            fc.MarkdownLinkURL,
		Unicode:            fc.Unicode,
		PreserveNewLines:   fc.PreserveNewLines,
	}

	firstFileIdx, lastFileIdx := nonNilFileBounds(files)
	if strings.TrimSpace(text) == "" && firstFileIdx == -1 {
		return
	}

	target, from, collapsed := u.scrollbackTargetAndFrom(br, channelName, scrollbackUser, nick)
	hasContext := (brCfg.PrefixContext || brCfg.SuffixContext) && nick != systemUser

	var scrollbackContext string
	if hasContext {
		scrollbackContext = u.prefixContextFor(br, channelID, msgID, parentID, "scrollback")
	}

	isAction := strings.HasPrefix(text, "\x01ACTION ") && strings.HasSuffix(text, "\x01")
	if isAction {
		text = text[8 : len(text)-1]
	}

	// Search terms are highlighted below, which could match the digits of the color codes.
	var hasColoredReply bool
	if len(searchRegexes) == 0 {
		text, hasColoredReply = colorizeReplyContext(text, parentID, brCfg.ReplyContextColor)
	}

	hardLineSplit := u.cfg.Current().HardLineSplit
	wrapLen := u.scrollbackWrapLimit(target, from, scrollbackContext, tsStr, hasColoredReply, isAction, hardLineSplit)

	textToProcess := utils.WrapMessage(text, wrapLen, hardLineSplit)

	lines := collectProcessedLines(textToProcess, opts)
	if len(lines) == 0 && firstFileIdx == -1 {
		return
	}

	if collapsed {
		u.ensureMessagesChannel()
	}

	replyContextOpen := false

	suffixOnly := !brCfg.PrefixContext && brCfg.SuffixContext
	showMulti := brCfg.ShowContextMulti

	for i, line := range lines {
		if hasColoredReply {
			prevLine := line

			line, replyContextOpen = keepReplyContextColor(line, replyContextOpen, brCfg.ReplyContextColor)
			if line == "" && prevLine != "" {
				continue
			}
		}

		if nick == systemUser && !isAction && line != "" {
			line = "\x1d" + line + "\x1d"
		}

		// Also handle single-line CTCP actions if any line retained the envelope.
		lineAction := isAction
		if !lineAction && strings.HasPrefix(line, "\x01ACTION ") && strings.HasSuffix(line, "\x01") {
			lineAction = true
			line = line[8 : len(line)-1]
		}

		if len(searchRegexes) > 0 {
			for _, re := range searchRegexes {
				line = re.ReplaceAllString(line, "\x02$1\x02")
			}
		}

		currContext := ""
		showContext := showMulti || (!suffixOnly && i == 0) || (suffixOnly && lastFileIdx == -1 && i == len(lines)-1)

		if showContext {
			currContext = scrollbackContext
		}

		if showContext && i == 0 && !showMulti && brCfg.PrefixContext && currContext != "" && isTableTopBorder(line) {
			formatScrollbackMsg(u, br, target, from, tsStr, timeTag, currContext, "")
			currContext = ""
		}

		if lineAction {
			line = "\x01ACTION " + line + "\x01"
		}

		formatScrollbackMsg(u, br, target, from, tsStr, timeTag, currContext, line)
	}

	for i, f := range files {
		if f == nil {
			continue
		}

		fileMsg := formatFileDownloadMessage(f, fc)
		currContext := ""
		showContext := showMulti || (!suffixOnly && len(lines) == 0 && i == firstFileIdx) || (suffixOnly && i == lastFileIdx)

		if showContext {
			currContext = scrollbackContext
		}

		formatScrollbackMsg(u, br, target, from, tsStr, timeTag, currContext, fileMsg)
	}
}

func (u *User) scrollbackTargetAndFrom(br bridge.Bridger, channel string, user *User, nick string) (string, string, bool) {
	from := nick
	otherNick := channel

	if user != nil {
		otherNick = u.sanitizeNick(user.getNick())
	}

	switch {
	case u.sharedCfgFor(br).CollapseScrollback:
		if strings.HasPrefix(channel, "#") {
			from = sanitizeIRCPrefixField(nick + "/" + channel)
		} else if otherNick != "" {
			from = sanitizeIRCPrefixField(nick + "/" + otherNick)
		}

		return "&messages", from, true //nolint:goconst
	case strings.HasPrefix(channel, "#"):
		return channel, from, false
	default:
		// Direct Message routing:
		// Outbound (we spoke): target is the other person's nick -> routes to their query window
		// Inbound (they spoke): target is our nick -> routes to their query window
		myNick := u.getNick()
		if nick == myNick && otherNick != "" {
			return otherNick, from, false
		}

		return myNick, from, false
	}
}

func (u *User) scrollbackWrapLimit(target, from, scrollbackContext, tsStr string, hasColoredReply, isAction, hardLineSplit bool) int {
	wrapLen := u.maxLineLength()
	if wrapLen <= 0 {
		return wrapLen
	}

	if hardLineSplit {
		wrapLen = max(min(wrapLen, wireTextBudget(u.scrollbackWirePrefix(from), irc.PRIVMSG, target, wrapLen)), 1)
	}

	if scrollbackContext != "" {
		wrapLen = max(wrapLen-len(scrollbackContext)-1, 1)
	}

	if tsStr != "" {
		wrapLen = max(wrapLen-len(tsStr)-3, 1)
	}

	if isAction {
		wrapLen = max(wrapLen-len("\x01ACTION \x01"), 1)
	}

	if hasColoredReply && wrapLen > 2*replyContextColorReserve {
		wrapLen -= replyContextColorReserve
	}

	return wrapLen
}

func (u *User) scrollbackWirePrefix(from string) *irc.Prefix {
	if from == u.getNick() {
		return u.Prefix()
	}

	if usr, ok := u.Srv.HasUser(from); ok {
		return usr.Prefix()
	}

	safeFrom := sanitizeIRCPrefixField(from)

	return &irc.Prefix{Name: safeFrom, User: safeFrom, Host: u.Srv.Name()}
}

func formatScrollbackMsg(u *User, br bridge.Bridger, target, from, tsStr, timeTag, threadMsgID, msgText string) {
	// Safely unwrap CTCP actions
	isAction := strings.HasPrefix(msgText, "\x01ACTION ") && strings.HasSuffix(msgText, "\x01")
	if isAction {
		msgText = msgText[8 : len(msgText)-1]
	}

	var msg string

	switch {
	case threadMsgID != "":
		msg = u.formatContextMessageFor(br, tsStr, threadMsgID, msgText)
	case tsStr != "":
		msg = "[" + tsStr + "] " + msgText
	default:
		msg = msgText
	}

	// Re-wrap the entire payload so the IRC client parses it
	if isAction {
		msg = "\x01ACTION " + msg + "\x01"
	}

	u.sendScrollback(target, from, msg, timeTag)
}

func (u *User) sendScrollback(target, from, msg, timeTag string) {
	if strings.HasPrefix(target, "#") {
		if ch, ok := u.Srv.HasChannel(target); !ok || !ch.HasUser(u) {
			return
		}
	}

	prefix := u.scrollbackWirePrefix(from)

	isAction := strings.HasPrefix(msg, "\x01ACTION ") && strings.HasSuffix(msg, "\x01")
	hardLineSplit := u.cfg.Current().HardLineSplit

	wrapLimit := u.maxLineLength()
	if hardLineSplit {
		wrapLimit = max(min(wrapLimit, wireTextBudget(prefix, irc.PRIVMSG, target, wrapLimit)), 1)
	}

	if isAction {
		msg = msg[8 : len(msg)-1]
		wrapLimit = max(wrapLimit-9, 1)
	}

	for line := range strings.SplitSeq(wrapWireLine(msg, wrapLimit, hardLineSplit), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if isAction {
			line = "\x01ACTION " + line + "\x01"
		}

		cmd := irc.PRIVMSG
		msgPrefix := prefix

		if timeTag != "" {
			cmd = buildServerTimeCommand(timeTag, prefix, irc.PRIVMSG)
			msgPrefix = nil
		}

		_ = u.encodeSingle(&irc.Message{
			Prefix:        msgPrefix,
			Command:       cmd,
			Params:        []string{target},
			Trailing:      line,
			EmptyTrailing: true,
		}, false)
	}
}

func updateLastViewedChannel(ctx context.Context, u *User, toUser *User, br bridge.Bridger, rawChannel string) {
	channelName := strings.TrimPrefix(rawChannel, "#")

	channelID := br.GetChannelID(ctx, channelName, bridgeTeamID(br))
	if u.isSessionStale(br, ctx) {
		return
	}

	if channelID == "" {
		u.MsgUser(toUser, "channel does not exist")
		return
	}

	br.UpdateLastViewed(ctx, channelID)

	if u.isSessionStale(br, ctx) {
		return
	}

	u.MsgUser(toUser, fmt.Sprintf("set viewed for %s", channelName))
}

func updatelastviewed(u *User, toUser *User, args []string, service string) {
	if service != serviceMattermost && service != serviceMatrix && service != serviceSlack && service != serviceMsTeams && service != serviceGoogleChat && service != serviceRocketChat {
		u.MsgUser(toUser, "not implemented")
		return
	}

	if len(args) != 1 {
		u.MsgUser(toUser, "need UPDATELASTVIEWED <channel>")
		u.MsgUser(toUser, "e.g. UPDATELASTVIEWED #bugs")

		return
	}

	br := u.currentBridge()
	if br == nil {
		return
	}

	ctx := u.sessionContext()

	if strings.HasPrefix(args[0], "#") {
		updateLastViewedChannel(ctx, u, toUser, br, args[0])
		return
	}

	updateUser, exists := u.Srv.HasUser(args[0])
	if !exists || !updateUser.Ghost || isServiceUser(updateUser) {
		u.MsgUser(toUser, fmt.Sprintf("user %s does not exist", args[0]))
		return
	}

	updateUserID := updateUser.getUser()

	err := br.UpdateLastViewedUser(ctx, updateUserID)
	if u.isSessionStale(br, ctx) {
		return
	}

	if err != nil {
		u.MsgUser(toUser, fmt.Sprintf("updatelastviewed for %#v failed: %s", updateUserID, err))
	}
}

func verify(u *User, toUser *User, args []string, service string) {
	br := u.currentBridge()
	v, ok := br.(interface {
		Verify(ctx context.Context, action, user string) (string, error)
	})

	if !ok {
		u.MsgUser(toUser, "verification is not supported by this service")
		return
	}

	if len(args) == 0 || len(args) > 2 || args[0] == helpArg || (len(args) == 2 && !strings.EqualFold(args[0], "start")) {
		u.MsgUser(toUser, "usage: VERIFY START [user]|ACCEPT|SAS|CONFIRM|MISMATCH|CANCEL")
		return
	}

	var user string
	if len(args) == 2 {
		user = args[1]
	}

	ctx := u.sessionContext()

	msg, err := v.Verify(ctx, strings.ToLower(args[0]), user)
	if u.isSessionStale(br, ctx) {
		return
	}

	if err != nil {
		u.MsgUser(toUser, "verify: "+err.Error())
		return
	}

	u.MsgUser(toUser, msg)
}

var cmds = map[string]Command{
	"channel":          {handler: channelCmd, login: true, minParams: 2, maxParams: 3},
	"details":          {handler: details, login: true, minParams: 1, maxParams: 1},
	"download":         {handler: downloadAttachmentCmd, login: true, minParams: 1, maxParams: 2},
	"header":           {handler: channelHeader, login: true, minParams: 2, maxParams: -1},
	"lastsent":         {handler: lastsent, login: true, minParams: 0, maxParams: 0},
	"link":             {handler: linkDevice, login: false, minParams: 0, maxParams: 3},
	serviceCmdLogin:    {handler: login, minParams: 2, maxParams: 5},
	serviceCmdLogout:   {handler: logout, login: true, minParams: 0, maxParams: 0},
	"part":             {handler: part, login: true, minParams: 1, maxParams: 1},
	"permalink":        {handler: permalink, login: true, minParams: 0, maxParams: 2},
	"ping":             {handler: ping, login: true, minParams: 0, maxParams: 1},
	"replay":           {handler: replay, login: true, minParams: 1, maxParams: 2},
	"replied":          {handler: repliedCmd, login: true, minParams: 0, maxParams: -1},
	"scrollback":       {handler: scrollback, login: true, minParams: 1, maxParams: 3},
	"search":           {handler: search, login: true, minParams: 1, maxParams: -1},
	"searchusers":      {handler: searchUsers, login: true, minParams: 1, maxParams: -1},
	"summarize":        {handler: summarize, login: true, minParams: 1, maxParams: 5},
	"summary":          {handler: summarize, login: true, minParams: 1, maxParams: 5},
	"tldr":             {handler: summarize, login: true, minParams: 1, maxParams: 5},
	"updatelastviewed": {handler: updatelastviewed, login: true, minParams: 1, maxParams: 1},
	"verify":           {handler: verify, login: true, minParams: 1, maxParams: 2},
}

func sendUnknownServiceCmdHelp(u *User, toUser *User) {
	keys := make([]string, 0, len(cmds))
	for k := range cmds {
		keys = append(keys, k)
	}

	sort.Strings(keys)

	u.MsgUser(toUser, "possible commands: "+strings.Join(keys, ", "))
	u.MsgUser(toUser, "<command> help for more info")
}

func (u *User) handleServiceBot(service string, toUser *User, msg string) {
	br, protocol, reachable := u.resolveService(service)
	if !reachable {
		_ = u.Srv.EncodeMessage(u, irc.ERR_NOSUCHNICK, []string{u.getNick(), service}, "No such nick/channel")
		return
	}

	// The generic bot can't tell which bridge to login to.
	if protocol == "" {
		u.MsgUser(toUser, "You're not logged in. Use /msg <mattermost|slack|matrix|msteams|googlechat|rocketchat|signal|whatsapp|mastodon> login")
		return
	}

	commands, err := parseCommandString(msg)
	if err != nil {
		if isSensitiveServiceTrailing(msg) {
			u.MsgUser(toUser, "login command is improperly formatted (check quotes/escapes)")
		} else {
			u.MsgUser(toUser, fmt.Sprintf("\"%s\" is improperly formatted", msg))
		}

		return
	}

	// An empty command (e.g. only quotes) parses without an error.
	var (
		cmd Command
		ok  bool
	)
	if len(commands) > 0 {
		cmd, ok = cmds[strings.ToLower(commands[0])]
	}

	if !ok {
		sendUnknownServiceCmdHelp(u, toUser)
		return
	}

	if cmd.login {
		if br == nil {
			u.MsgUser(toUser, "You're not logged in. Use LOGIN first.")
			return
		}
	}
	/*
		if cmd.minParams > len(commands[1:]) {
			u.MsgUser(toUser, fmt.Sprintf("%s requires at least %v arguments", commands[0], cmd.minParams))
			return
		}
	*/
	if cmd.maxParams > -1 && len(commands[1:]) > cmd.maxParams && (protocol != serviceGoogleChat || !strings.EqualFold(commands[0], serviceCmdLogin)) {
		u.MsgUser(toUser, fmt.Sprintf("%s takes at most %v arguments", commands[0], cmd.maxParams))
		return
	}

	cmd.handler(u, toUser, commands[1:], protocol)
}

//nolint:gocyclo,funlen
func parseCommandString(line string) ([]string, error) {
	args := []string{}

	var (
		buf          strings.Builder
		escaped      bool
		doubleQuoted bool
		singleQuoted bool
		got          bool
	)

	for _, r := range line {
		// If the string is escaped
		if escaped {
			buf.WriteRune(r)

			escaped = false

			continue
		}

		// If "\"
		if r == '\\' {
			if singleQuoted {
				buf.WriteRune(r)
			} else {
				escaped = true
			}

			continue
		}

		// If it is whitespace
		if unicode.IsSpace(r) {
			if singleQuoted || doubleQuoted {
				buf.WriteRune(r)
			} else if got {
				args = append(args, buf.String())
				buf.Reset()

				got = false
			}

			continue
		}
		// If Quoted
		switch r {
		case '"':
			if !singleQuoted {
				doubleQuoted = !doubleQuoted
				got = true

				continue
			}
		case '\'':
			if !doubleQuoted {
				singleQuoted = !singleQuoted
				got = true

				continue
			}
		}

		got = true

		buf.WriteRune(r)
	}

	if got {
		args = append(args, buf.String())
	}

	if escaped || singleQuoted || doubleQuoted {
		return nil, errors.New("invalid command line string")
	}

	return args, nil
}

func lastsent(u *User, toUser *User, args []string, service string) {
	br := u.currentBridge()
	if br == nil {
		return
	}

	colorMode := br.BridgeConfig().ThreadContextColor

	for _, line := range br.GetLastSentMsgs() {
		u.MsgUser(toUser, colorizeLastSentLine(colorMode, line))
	}
}

//nolint:funlen,gocognit,gocyclo
func channelHeader(u *User, toUser *User, args []string, service string) {
	showHelp := func() {
		u.MsgUser(toUser, "need HEADER GET (#<channel>|<user>)")
		u.MsgUser(toUser, "e.g. HEADER GET #bugs")
		u.MsgUser(toUser, "need HEADER SET (#<channel>|<user>) <new header>")
		u.MsgUser(toUser, "e.g. HEADER SET #bugs I have just set a new header here")
		u.MsgUser(toUser, "need HEADER UPDATE (#<channel>|<user>) s/search/replace/")
		u.MsgUser(toUser, "e.g. HEADER UPDATE #bugs s/my topic/updated my new topic with stuff/")
	}

	if len(args) < 2 {
		showHelp()
		return
	}

	cmd := strings.ToLower(args[0])
	channel := args[1]

	// Both SET and UPDATE require additional arguments
	if cmd == "set" || cmd == "update" {
		if len(args) <= 2 {
			showHelp()
			return
		}

		args = args[2:]
	}

	br := u.currentBridge()
	if br == nil {
		return
	}

	ctx := u.sessionContext()

	var channelID, channelName, dmNick string

	DMUser, exists := u.Srv.HasUser(channel)

	switch {
	case strings.HasPrefix(channel, "#"):
		channelName = strings.TrimPrefix(channel, "#")
		channelID = br.GetChannelID(ctx, channelName, bridgeTeamID(br))
	case exists && DMUser.Ghost && !isServiceUser(DMUser):
		dmNick = DMUser.getNick()
		channelName = br.GetDMChannelName(u.getUser(), DMUser.getUser())
		channelID = br.GetChannelID(ctx, channelName, bridgeTeamID(br))
	default:
		showHelp()
		return
	}

	if u.isSessionStale(br, ctx) {
		return
	}

	if channelID == "" {
		u.MsgUser(toUser, "channel does not exist")
		return
	}

	switch cmd {
	case "get":
		currentHeader := br.Topic(ctx, channelID)
		if u.isSessionStale(br, ctx) {
			return
		}

		u.MsgUser(toUser, channel+"'s channel header is: "+currentHeader)

	case "set":
		newHeader := strings.Join(args, " ")

		err := br.SetTopic(ctx, channelID, newHeader)
		if u.isSessionStale(br, ctx) {
			return
		}

		if err != nil {
			u.MsgUser(toUser, "failed to set header: "+err.Error())
		} else {
			u.MsgUser(toUser, channel+"'s channel header updated successfully.")
			_ = u.pushDMTopic(channelID, dmNick, newHeader, true)
		}

	case "update":
		payload := strings.Join(args, " ")

		// Basic check for the sed-like substitute string (e.g. "s/old/new/")
		if len(payload) < 4 || payload[0] != 's' {
			u.MsgUser(toUser, "update format must be s/search/replace/")
			return
		}

		// Use the character right after 's' as the delimiter (usually '/')
		delim := string(payload[1])

		// Split into a max of 3 parts to allow delimiters inside the replacement text if needed
		parts := strings.SplitN(payload[2:], delim, 3)
		if len(parts) < 2 {
			u.MsgUser(toUser, "update format must be s/search/replace/")
			return
		}

		searchPattern := parts[0]
		replaceStr := parts[1]

		// Compile the regex pattern
		re, err := regexp.Compile(searchPattern)
		if err != nil {
			u.MsgUser(toUser, "invalid regex pattern: "+err.Error())
			return
		}

		currentHeader := br.Topic(ctx, channelID)
		if u.isSessionStale(br, ctx) {
			return
		}

		newHeader := re.ReplaceAllString(currentHeader, replaceStr)

		if newHeader == currentHeader {
			u.MsgUser(toUser, "header unchanged (no match found for '"+searchPattern+"')")
			return
		}

		err = br.SetTopic(ctx, channelID, newHeader)
		if u.isSessionStale(br, ctx) {
			return
		}

		if err != nil {
			u.MsgUser(toUser, "failed to update header: "+err.Error())
		} else {
			u.MsgUser(toUser, channel+"'s channel header updated to: "+newHeader)
			_ = u.pushDMTopic(channelID, dmNick, newHeader, true)
		}

	default:
		showHelp()
		return
	}
}

func channelCmdErr(err error, fallback string) string {
	if err != nil {
		return err.Error()
	}

	return fallback
}

func channelCmd(u *User, toUser *User, args []string, service string) {
	showHelp := func() {
		u.MsgUser(toUser, "need CHANNEL CREATE #<channel> [public|private]")
		u.MsgUser(toUser, "e.g. CHANNEL CREATE #new-bugs")
		u.MsgUser(toUser, "e.g. CHANNEL CREATE #secret-bugs private")
		u.MsgUser(toUser, "need CHANNEL INFO (#<channel>|<id>)")
		u.MsgUser(toUser, "e.g. CHANNEL INFO #bugs")
	}

	if len(args) < 2 {
		showHelp()
		return
	}

	cmd := strings.ToLower(args[0])
	channelStr := args[1]

	br := u.currentBridge()
	if br == nil {
		return
	}

	ctx := u.sessionContext()

	// Strip the '#' for API calls
	channelName := strings.TrimPrefix(channelStr, "#")

	switch cmd {
	case "create":
		channelType := ""
		if len(args) > 2 {
			channelType = args[2]
		}

		info, err := br.CreateChannel(ctx, channelName, channelType)
		if u.isSessionStale(br, ctx) {
			return
		}

		if err != nil || info == nil {
			u.MsgUser(toUser, "failed to create channel: "+channelCmdErr(err, "empty channel response"))
			return
		}

		typeStr := "public"
		if info.Private {
			typeStr = "private"
		}

		u.MsgUser(toUser, fmt.Sprintf("Channel %s (%s) created successfully.", channelStr, typeStr))
		u.MsgUser(toUser, "ID: "+info.ID)

	case "info":
		channelInfoCmd(ctx, u, br, toUser, channelName)

	default:
		showHelp()
	}
}

func channelInfoCmd(ctx context.Context, u *User, br bridge.Bridger, toUser *User, channelName string) {
	// Try to resolve it as a channel name first
	channelID := br.GetChannelID(ctx, channelName, bridgeTeamID(br))
	if u.isSessionStale(br, ctx) {
		return
	}

	// If that fails, assume the input is directly an ID
	if channelID == "" {
		channelID = channelName
	}

	info, err := br.GetChannel(ctx, channelID)
	if u.isSessionStale(br, ctx) {
		return
	}

	if err != nil || info == nil {
		u.MsgUser(toUser, "failed to get channel info: "+channelCmdErr(err, "channel not found"))
		return
	}

	displayName := "#" + info.Name
	if info.DM {
		displayName = "DM (" + info.Name + ")"
	}

	u.MsgUser(toUser, fmt.Sprintf("--- Channel Info for %s ---", displayName))
	u.MsgUser(toUser, "ID: "+info.ID)
	u.MsgUser(toUser, "Name: "+info.Name)

	isPrivate := "No"
	if info.Private {
		isPrivate = "Yes"
	}

	u.MsgUser(toUser, "Private: "+isPrivate)

	isDM := "No"
	if info.DM {
		isDM = "Yes"
	}

	u.MsgUser(toUser, "Direct Message: "+isDM)

	// Mattermost stores timestamps in milliseconds
	if info.DeleteAt > 0 {
		delTime := time.Unix(info.DeleteAt/1000, 0).Format(time.RFC1123)
		u.MsgUser(toUser, "Status: Deleted at "+delTime)
	} else {
		u.MsgUser(toUser, "Status: Active")
	}

	if info.LastPostAt > 0 {
		lastPost := time.Unix(info.LastPostAt/1000, 0).Format(time.RFC1123)
		u.MsgUser(toUser, "Last Post At: "+lastPost)
	} else {
		u.MsgUser(toUser, "Last Post At: Never")
	}

	u.MsgUser(toUser, "---------------------------")
}

func (u *User) respondService(toUser *User, text string, service ...string) {
	if toUser == nil {
		u.sendServerNotice(text, service...)

		return
	}

	u.MsgUser(toUser, text)
}

func (u *User) respondServiceRedacted(toUser *User, text string, service ...string) {
	if toUser == nil {
		u.sendRedactedServerNotice(text, service...)

		return
	}

	u.MsgUser(toUser, text)
}

func (u *User) respondDisallowedServer(toUser *User, server, service string) {
	wire := "not allowed to connect to " + server
	if toUser == nil {
		u.sendServerNoticeWithRedactedLog(wire, "not allowed to connect to "+config.RedactLogPayload(server), service)

		return
	}

	u.MsgUser(toUser, wire)
}
