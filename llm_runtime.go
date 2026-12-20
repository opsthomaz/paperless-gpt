package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"paperless-gpt/internal/claudecode"
	"paperless-gpt/internal/llmerrors"
	"paperless-gpt/ocr"

	"github.com/gin-gonic/gin"
	"github.com/tmc/langchaingo/llms"
)

// LLMMode selects how paperless-gpt reaches Claude.
//
//   - LLMModeAPI: the provider configured through the environment (LLM_PROVIDER /
//     VISION_LLM_PROVIDER — normally the metered Anthropic API with an API key).
//   - LLMModePersonal: the Claude Code CLI authenticated with a personal Claude
//     subscription (internal/claudecode). No API credits are consumed.
type LLMMode string

const (
	LLMModeAPI      LLMMode = "api"
	LLMModePersonal LLMMode = "personal"
)

// LLMModeConfig holds the model selection for one mode. Text and vision (OCR)
// can differ so OCR can run on a cheaper model than classification, or vice versa.
type LLMModeConfig struct {
	TextModel   string `json:"text_model"`
	VisionModel string `json:"vision_model"`
}

// LLMSettings is the runtime-switchable provider selection, persisted to
// config/llm-settings.json. Both modes keep their own models so toggling back
// and forth restores each mode's previous choice.
type LLMSettings struct {
	Mode     LLMMode       `json:"mode"`
	API      LLMModeConfig `json:"api"`
	Personal LLMModeConfig `json:"personal"`
}

// llmSettingsFile is the JSON file under configDir that stores LLMSettings.
const llmSettingsFile = "llm-settings.json"

// resolvedLLM is the concrete provider/model pair a mode resolves to. It is what
// the running LLM and OCR provider were built from, and what the UI shows as
// "active now".
type resolvedLLM struct {
	Mode           LLMMode `json:"mode"`
	TextProvider   string  `json:"text_provider"`
	TextModel      string  `json:"text_model"`
	VisionProvider string  `json:"vision_provider"`
	VisionModel    string  `json:"vision_model"`
	OCREnabled     bool    `json:"ocr_enabled"`
	// Error says why the selected mode is not running, when it could not be
	// started. No LLM calls are made while it is set: the service waits for
	// the problem to be fixed instead of switching to the other mode.
	Error string `json:"error,omitempty"`
}

// llmModelOption is one catalog entry offered in the settings UI.
type llmModelOption struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Hint  string `json:"hint"`
}

// personalDefaultModel is the model used when no personal-mode model has been
// chosen yet. Opus 5.5 gives the best OCR and classification quality; pick
// another entry in the settings UI to trade quality for subscription quota.
const personalDefaultModel = "claude-opus-5-5"

// llmModelCatalog lists the models offered per mode. IDs are what gets sent to
// the provider; the UI also allows a free-form entry. Prices are Anthropic API
// list prices per 1M input/output tokens as of 2026-12-18 (platform.claude.com/docs/en/about-claude/pricing).
func llmModelCatalog() map[LLMMode][]llmModelOption {
	return map[LLMMode][]llmModelOption{
		LLMModeAPI: {
			// Current generation.
			{ID: "claude-opus-5-5", Label: "Claude Opus 5.5", Hint: "$4 / $20 per 1M tokens · default · best quality for OCR and classification"},
			{ID: "claude-sonnet-5-5", Label: "Claude Sonnet 5.5", Hint: "$2 / $10 per 1M tokens · good balance of speed and quality"},
			{ID: "claude-haiku-5-5", Label: "Claude Haiku 5.5", Hint: "$0.10 / $0.50 per 1M tokens · cheapest · check OCR quality on hard scans"},
			{ID: "claude-fable-5-2", Label: "Claude Fable 5.2", Hint: "$8 / $40 per 1M tokens · most capable · overkill for most documents"},
			// Earlier models still served by the API.
			{ID: "claude-opus-5", Label: "Claude Opus 5", Hint: "$5 / $25 per 1M tokens · previous Opus"},
			{ID: "claude-opus-4-8", Label: "Claude Opus 4.8", Hint: "$5 / $25 per 1M tokens · older Opus"},
			{ID: "claude-sonnet-5", Label: "Claude Sonnet 5", Hint: "$2 / $10 per 1M tokens · previous Sonnet"},
			{ID: "claude-sonnet-4-6", Label: "Claude Sonnet 4.6", Hint: "$3 / $15 per 1M tokens · older Sonnet"},
			{ID: "claude-haiku-4-5", Label: "Claude Haiku 4.5", Hint: "$1 / $5 per 1M tokens · previous Haiku"},
			{ID: "claude-fable-5-1", Label: "Claude Fable 5.1", Hint: "$10 / $50 per 1M tokens · previous Fable"},
		},
		LLMModePersonal: {
			{ID: "claude-opus-5-5", Label: "Claude Opus 5.5", Hint: "Default · best quality for OCR and classification · uses more subscription quota"},
			{ID: "claude-sonnet-5-5", Label: "Claude Sonnet 5.5", Hint: "Faster · lighter on subscription quota"},
			{ID: "claude-haiku-5-5", Label: "Claude Haiku 5.5", Hint: "Fastest · lowest quota use · weaker on hard scans"},
			// Aliases follow whatever the installed Claude Code CLI maps them to.
			{ID: "opus", Label: "Opus (latest alias)", Hint: "Tracks the newest Opus the CLI knows"},
			{ID: "sonnet", Label: "Sonnet (latest alias)", Hint: "Tracks the newest Sonnet the CLI knows"},
			{ID: "haiku", Label: "Haiku (latest alias)", Hint: "Tracks the newest Haiku the CLI knows"},
		},
	}
}

// apiTextProvider returns the text provider used in API mode: whatever
// LLM_PROVIDER says, except that "claudecode" (personal mode's provider) maps
// to the Anthropic API so the two modes are always distinct.
func apiTextProvider() string {
	p := strings.ToLower(strings.TrimSpace(llmProvider))
	if p == "" || p == "claudecode" {
		return "anthropic"
	}
	return p
}

// apiVisionProvider returns the vision provider used in API mode, or "" when
// vision OCR is not configured in the environment (OCR disabled in API mode).
func apiVisionProvider() string {
	p := strings.ToLower(strings.TrimSpace(visionLlmProvider))
	if p == "claudecode" {
		return "anthropic"
	}
	return p
}

// defaultLLMSettings derives the initial settings from the environment so a
// fresh install behaves exactly like the compose file says. Env models fill the
// mode they belong to; personal mode falls back to Sonnet.
func defaultLLMSettings() LLMSettings {
	s := LLMSettings{Mode: LLMModeAPI}
	if strings.EqualFold(llmProvider, "claudecode") {
		s.Mode = LLMModePersonal
		s.Personal.TextModel = llmModel
	} else {
		s.API.TextModel = llmModel
	}
	if strings.EqualFold(visionLlmProvider, "claudecode") {
		s.Personal.VisionModel = visionLlmModel
	} else {
		s.API.VisionModel = visionLlmModel
	}
	if s.Personal.TextModel == "" {
		s.Personal.TextModel = personalDefaultModel
	}
	if s.Personal.VisionModel == "" {
		s.Personal.VisionModel = personalDefaultModel
	}
	return s
}

// loadLLMSettings reads the persisted settings. It returns found=false with a
// nil error when there is no settings file (a fresh install: the caller uses
// defaultLLMSettings()). A file that exists but cannot be read, parsed or
// validated is an error: the selection someone made is unknown or unusable,
// and the caller must not guess a mode in its place. In that case the
// settings are returned as far as they could be read.
func loadLLMSettings() (s LLMSettings, found bool, err error) {
	path := filepath.Join(configDir, llmSettingsFile)
	// #nosec G304 -- path is anchored to the application-owned config directory.
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return LLMSettings{}, false, nil
		}
		return LLMSettings{}, true, fmt.Errorf("reading %s: %w", path, err)
	}
	if err := json.Unmarshal(data, &s); err != nil {
		return LLMSettings{}, true, fmt.Errorf("parsing %s: %w", path, err)
	}
	if _, err := resolveLLMSettings(s); err != nil {
		return s, true, fmt.Errorf("%s holds an invalid selection: %w", path, err)
	}
	return s, true, nil
}

// saveLLMSettings persists s to config/llm-settings.json (no secrets inside).
// The file is replaced atomically: the new content is written to a temporary
// file in the same directory, flushed to disk and renamed over the old file,
// so a crash or a full disk leaves either the old selection or the new one,
// never a torn file.
func saveLLMSettings(s LLMSettings) error {
	if err := os.MkdirAll(configDir, 0750); err != nil {
		return err
	}
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	target := filepath.Join(configDir, llmSettingsFile)
	tmp, err := os.CreateTemp(configDir, llmSettingsFile+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	// Until the rename succeeded, the temporary file must not stay behind.
	renamed := false
	defer func() {
		if !renamed {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0600); err != nil {
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, target); err != nil {
		return err
	}
	renamed = true
	// Make the rename itself durable. A failure here cannot be undone and
	// the new file is in place, so it is only logged.
	if dir, err := os.Open(configDir); err == nil { // #nosec G304 -- the application's own config directory
		if err := dir.Sync(); err != nil {
			log.Debugf("Could not sync %s after saving %s: %v", configDir, llmSettingsFile, err)
		}
		_ = dir.Close()
	}
	return nil
}

// resolveLLMSettings maps a mode/model selection to concrete providers and
// validates it. Personal mode always uses the claudecode provider for both
// paths; API mode uses the environment providers.
func resolveLLMSettings(s LLMSettings) (resolvedLLM, error) {
	var r resolvedLLM
	switch s.Mode {
	case LLMModeAPI:
		r = resolvedLLM{
			Mode:           LLMModeAPI,
			TextProvider:   apiTextProvider(),
			TextModel:      strings.TrimSpace(s.API.TextModel),
			VisionProvider: apiVisionProvider(),
			VisionModel:    strings.TrimSpace(s.API.VisionModel),
		}
	case LLMModePersonal:
		r = resolvedLLM{
			Mode:           LLMModePersonal,
			TextProvider:   "claudecode",
			TextModel:      strings.TrimSpace(s.Personal.TextModel),
			VisionProvider: "claudecode",
			VisionModel:    strings.TrimSpace(s.Personal.VisionModel),
		}
	default:
		return r, fmt.Errorf("unknown mode %q (expected %q or %q)", s.Mode, LLMModeAPI, LLMModePersonal)
	}
	if r.TextModel == "" {
		return r, fmt.Errorf("%s mode: classification model is required", r.Mode)
	}
	if r.VisionProvider != "" && r.VisionModel == "" {
		return r, fmt.Errorf("%s mode: OCR / vision model is required", r.Mode)
	}
	r.OCREnabled = r.VisionProvider != ""
	return r, nil
}

// getLLM returns the current classification LLM. Callers hold the returned
// value for the duration of their call, so an in-flight request keeps using the
// provider it started with even if the settings are switched meanwhile.
func (app *App) getLLM() llms.Model {
	app.llmMu.RLock()
	defer app.llmMu.RUnlock()
	return app.LLM
}

// getOCRProvider returns the current OCR provider (nil when OCR is disabled).
func (app *App) getOCRProvider() ocr.Provider {
	app.llmMu.RLock()
	defer app.llmMu.RUnlock()
	return app.ocrProvider
}

// getOCRProviderLabel returns the description of the current OCR provider
// that is stored with OCR run records ("llm (anthropic/claude-opus-5-5)").
func (app *App) getOCRProviderLabel() string {
	app.llmMu.RLock()
	defer app.llmMu.RUnlock()
	return app.ocrProviderLabel
}

// currentLLMState returns the persisted selection and what it resolved to.
func (app *App) currentLLMState() (LLMSettings, resolvedLLM) {
	app.llmMu.RLock()
	defer app.llmMu.RUnlock()
	return app.llmSettings, app.llmActive
}

// llmConfigOverrides returns the provider and model environment variables
// whose value the active selection replaces, with the value in effect. It is
// empty while the selection matches the environment.
func (app *App) llmConfigOverrides() map[string]string {
	_, active := app.currentLLMState()
	overrides := map[string]string{}
	if active.Mode == "" {
		return overrides
	}
	if !strings.EqualFold(strings.TrimSpace(llmProvider), active.TextProvider) {
		overrides["LLM_PROVIDER"] = active.TextProvider
	}
	if llmModel != active.TextModel {
		overrides["LLM_MODEL"] = active.TextModel
	}
	// The vision provider and model only follow the selection for LLM OCR.
	if app.ocrConfigBase.Provider == "llm" && active.VisionProvider != "" {
		if !strings.EqualFold(strings.TrimSpace(visionLlmProvider), active.VisionProvider) {
			overrides["VISION_LLM_PROVIDER"] = active.VisionProvider
		}
		if visionLlmModel != active.VisionModel {
			overrides["VISION_LLM_MODEL"] = active.VisionModel
		}
	}
	return overrides
}

// buildOCRProviderFor builds the OCR provider for the resolved selection. Only
// the "llm" OCR provider follows the mode switch; any other OCR_PROVIDER (Azure,
// Google Document AI, Docling, …) is fixed at startup and returned unchanged.
func (app *App) buildOCRProviderFor(r resolvedLLM) (ocr.Provider, error) {
	base := app.ocrConfigBase
	if base.Provider != "llm" {
		return app.getOCRProvider(), nil
	}
	if r.VisionProvider == "" {
		log.Warn("OCR provider is set to LLM, but no vision provider is configured for this mode. OCR is disabled.")
		return nil, nil
	}
	if _, err := loadLLMRequestSettings(true); err != nil {
		return nil, err
	}
	cfg := base
	cfg.VisionLLMProvider = r.VisionProvider
	cfg.VisionLLMModel = r.VisionModel
	// Rate limit and OCR request settings for the vision model. Page-level
	// retries stay in the OCR code.
	cfg.VisionLLMWrap = wrapVisionLLMForOCR
	provider, err := ocr.NewProvider(cfg)
	if err != nil {
		return nil, err
	}
	if err := validateOCRProviderModeCompatibility("llm", app.ocrProcessMode, r.VisionProvider); err != nil {
		return nil, err
	}
	return provider, nil
}

// errLLMSettingsNotSaved is returned when a selection could not be written to
// disk. It was then not applied either.
var errLLMSettingsNotSaved = errors.New("saving the selection failed, nothing was changed")

// llmApplyMu serialises switching the selection, so the saved file and the
// running providers always belong to the same selection even when two
// requests switch at the same time. It is never held during an LLM call.
var llmApplyMu sync.Mutex

// applyLLMSettings validates s, builds the new classification LLM and OCR
// provider, and only then swaps them in. With persist=true the selection is
// written to disk first, so it survives restarts. Any failure, including a
// failed save, leaves the running providers, the selection in memory and the
// file as they were.
func (app *App) applyLLMSettings(s LLMSettings, persist bool) (resolvedLLM, error) {
	r, err := resolveLLMSettings(s)
	if err != nil {
		return r, err
	}
	if r.TextProvider == "claudecode" || r.VisionProvider == "claudecode" {
		if _, err := claudecode.LookPath(); err != nil {
			return r, fmt.Errorf("personal mode needs the Claude Code CLI inside the container (%v); rebuild the image", err)
		}
	}

	text, err := buildTextLLM(r.TextProvider, r.TextModel)
	if err != nil {
		return r, fmt.Errorf("classification model (%s/%s): %w", r.TextProvider, r.TextModel, err)
	}
	ocrProvider, err := app.buildOCRProviderFor(r)
	if err != nil {
		return r, fmt.Errorf("OCR / vision model (%s/%s): %w", r.VisionProvider, r.VisionModel, err)
	}
	r.OCREnabled = ocrProvider != nil

	llmApplyMu.Lock()
	defer llmApplyMu.Unlock()

	if persist {
		if err := saveLLMSettings(s); err != nil {
			log.Errorf("LLM settings could not be saved, so they were not applied: %v", err)
			return r, fmt.Errorf("%w: %w", errLLMSettingsNotSaved, err)
		}
	}

	app.llmMu.Lock()
	app.LLM = text
	app.ocrProvider = ocrProvider
	if app.ocrConfigBase.Provider == "llm" {
		// Run records name the provider that produced them.
		app.ocrProviderLabel = ocrProviderLabelFor(r.VisionProvider, r.VisionModel)
	}
	app.llmSettings = s
	app.llmActive = r
	app.llmMu.Unlock()

	log.Infof("LLM mode %s active: classification=%s/%s, OCR=%s/%s (ocr_enabled=%t)",
		r.Mode, r.TextProvider, r.TextModel, r.VisionProvider, r.VisionModel, r.OCREnabled)
	return r, nil
}

// unavailableLLM stands in for the classification LLM while the selected mode
// cannot be started. Every call fails with the reason, as an account or
// configuration error: retrying cannot help and the failure says nothing
// about the document.
type unavailableLLM struct{ err error }

func (u *unavailableLLM) Call(context.Context, string, ...llms.CallOption) (string, error) {
	return "", u.err
}

func (u *unavailableLLM) GenerateContent(context.Context, []llms.MessageContent, ...llms.CallOption) (*llms.ContentResponse, error) {
	return nil, u.err
}

// ClassifiesErrors keeps the retry wrapper from retrying the failure.
func (u *unavailableLLM) ClassifiesErrors() bool { return true }

// unavailableOCRProvider is the OCR counterpart of unavailableLLM.
type unavailableOCRProvider struct{ err error }

func (u *unavailableOCRProvider) ProcessImage(context.Context, []byte, int) (*ocr.OCRResult, error) {
	return nil, u.err
}

// holdLLM keeps the selection s without starting its providers, because they
// could not be started (cause). The service stays in the selected mode: it
// makes no LLM calls at all until the problem is fixed or someone saves
// another selection. It never switches to the other mode on its own, which
// for a selection of the personal account would mean spending API credits
// nobody agreed to.
func (app *App) holdLLM(s LLMSettings, cause error) {
	r, _ := resolveLLMSettings(s)
	if r.Mode == "" {
		r.Mode = s.Mode
	}
	r.OCREnabled = false
	r.Error = cause.Error()

	blocked := fmt.Errorf("%w: the selected AI provider could not be started (%v); "+
		"no LLM calls are made until this is fixed or a selection is saved in the settings",
		llmerrors.ErrAccount, cause)

	app.llmMu.Lock()
	app.LLM = &unavailableLLM{err: blocked}
	if app.ocrConfigBase.Provider == "llm" {
		app.ocrProvider = &unavailableOCRProvider{err: blocked}
		app.ocrProviderLabel = ocrProviderLabelFor(r.VisionProvider, r.VisionModel)
	}
	app.llmSettings = s
	app.llmActive = r
	app.llmMu.Unlock()

	log.Errorf("The selected AI provider (mode %q) could not be started: %v. The service makes no LLM calls "+
		"and does not switch to another mode on its own. Fix the problem and restart, or save a selection in the settings.",
		r.Mode, cause)
}

// initLLMRuntime builds the initial providers at startup. A saved selection
// is applied as it is. When it cannot be applied (the CLI is missing, a key
// is missing, the file is damaged) the service holds that selection without
// making LLM calls; it does not fall back to the environment defaults. Only
// when no selection was ever saved do the environment defaults apply.
func (app *App) initLLMRuntime() {
	if err := validateLLMEnvironment(); err != nil {
		log.Fatalf("Invalid LLM configuration: %v", err)
	}

	saved, found, loadErr := loadLLMSettings()
	switch {
	case loadErr != nil:
		// What was selected is unknown or unusable. Keep what could be read.
		// When not even the mode could, the settings form starts from the
		// environment defaults, and the error says that nothing is running.
		if saved.Mode != LLMModeAPI && saved.Mode != LLMModePersonal {
			saved = defaultLLMSettings()
			loadErr = fmt.Errorf("%w; which mode had been selected is unknown", loadErr)
		}
		app.holdLLM(saved, loadErr)
	case found:
		if _, err := app.applyLLMSettings(saved, false); err != nil {
			app.holdLLM(saved, err)
		}
	default:
		defaults := defaultLLMSettings()
		if _, err := app.applyLLMSettings(defaults, false); err != nil {
			if defaults.Mode == LLMModePersonal {
				// The environment selects the personal account; it must
				// not turn into anything else either.
				app.holdLLM(defaults, err)
				break
			}
			log.Fatalf("Failed to create LLM client: %v", err)
		}
	}
	app.warnIfPersonalModeNotReady()
}

// warnIfPersonalModeNotReady logs, at startup, when the personal account is
// selected but the CLI has no usable login. Calls would fail one by one with
// the same reason; this says it once, up front. The mode stays selected.
func (app *App) warnIfPersonalModeNotReady() {
	_, active := app.currentLLMState()
	if active.Mode != LLMModePersonal || active.Error != "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	status := personalLLMStatus(ctx, true)
	if status.CLIFound && !status.LoggedIn {
		log.Errorf("AI provider mode \"personal\" is selected but the Claude Code CLI is not logged in: %s "+
			"LLM calls will fail until it is; the service does not switch to API credits on its own.", status.Detail)
	}
}

// ---- status -----------------------------------------------------------------

// llmAPIStatus reports whether API mode has usable credentials (derived from
// environment variables only; no network call).
type llmAPIStatus struct {
	Provider   string `json:"provider"`
	Configured bool   `json:"configured"`
	Detail     string `json:"detail"`
}

// llmPersonalStatus reports whether personal mode can work: CLI present, its
// version, and the subscription login state as seen from inside the container.
type llmPersonalStatus struct {
	CLIFound   bool      `json:"cli_found"`
	CLIVersion string    `json:"cli_version"`
	LoggedIn   bool      `json:"logged_in"`
	AuthMethod string    `json:"auth_method"`
	Email      string    `json:"email"`
	Detail     string    `json:"detail"`
	CheckedAt  time.Time `json:"checked_at"`
}

// apiLLMStatus reports whether API mode has the credentials it needs, without
// making a network call.
func apiLLMStatus() llmAPIStatus {
	p := apiTextProvider()
	st := llmAPIStatus{Provider: p}
	switch p {
	case "anthropic":
		st.Configured = os.Getenv("ANTHROPIC_API_KEY") != ""
		if st.Configured {
			st.Detail = "ANTHROPIC_API_KEY is set (billed per token; needs a positive credit balance)"
		} else {
			st.Detail = "ANTHROPIC_API_KEY is not set"
		}
	case "openai":
		st.Configured = os.Getenv("OPENAI_API_KEY") != "" || os.Getenv("OPENAI_BASE_URL") != ""
		st.Detail = "OPENAI_API_KEY / OPENAI_BASE_URL"
	case "mistral":
		st.Configured = os.Getenv("MISTRAL_API_KEY") != ""
		st.Detail = "MISTRAL_API_KEY"
	case "googleai":
		st.Configured = os.Getenv("GOOGLEAI_API_KEY") != ""
		st.Detail = "GOOGLEAI_API_KEY"
	case "ollama":
		st.Configured = true
		st.Detail = "local Ollama server (OLLAMA_HOST)"
	default:
		st.Configured = true
		st.Detail = "configured through environment variables"
	}
	if apiVisionProvider() == "" {
		st.Detail += " · OCR disabled in this mode (VISION_LLM_PROVIDER not set)"
	}
	return st
}

// personalStatusCache throttles the CLI probes (`claude --version`,
// `claude auth status`) that back the settings page; each spawns a process.
// mu guards the fields and is held only to read or write them. probe lets one
// probe run at a time, so a slow CLI makes later requests wait for that one
// probe instead of starting more processes.
var personalStatusCache struct {
	mu    sync.Mutex
	probe sync.Mutex
	at    time.Time
	val   llmPersonalStatus
	last  bool
}

// personalStatusTTL is how long a CLI probe result is reused before re-probing.
const personalStatusTTL = 30 * time.Second

// cachedPersonalStatus returns the cached probe result while it is fresh.
func cachedPersonalStatus() (llmPersonalStatus, bool) {
	personalStatusCache.mu.Lock()
	defer personalStatusCache.mu.Unlock()
	if personalStatusCache.last && time.Since(personalStatusCache.at) < personalStatusTTL {
		return personalStatusCache.val, true
	}
	return llmPersonalStatus{}, false
}

// invalidatePersonalStatus drops the cached probe result.
func invalidatePersonalStatus() {
	personalStatusCache.mu.Lock()
	personalStatusCache.last = false
	personalStatusCache.mu.Unlock()
}

// personalLLMStatus probes the Claude Code CLI and reports whether personal mode
// can work: binary present, version, and login state. Results are cached for
// personalStatusTTL unless refresh is true. A probe that was cut short by its
// context is returned but not cached.
func personalLLMStatus(ctx context.Context, refresh bool) llmPersonalStatus {
	if !refresh {
		if st, ok := cachedPersonalStatus(); ok {
			return st
		}
	}

	personalStatusCache.probe.Lock()
	defer personalStatusCache.probe.Unlock()
	if !refresh {
		// Another request may have probed while this one waited.
		if st, ok := cachedPersonalStatus(); ok {
			return st
		}
	}

	st := llmPersonalStatus{CheckedAt: time.Now()}
	if _, err := claudecode.LookPath(); err != nil {
		st.Detail = "Claude Code CLI not found in the container. Rebuild the image (the Dockerfile installs it)."
	} else {
		st.CLIFound = true
		if v, err := claudecode.Version(ctx); err == nil {
			st.CLIVersion = v
		} else {
			log.Warnf("claude --version failed: %v", err)
		}
		auth, err := claudecode.CheckAuth(ctx)
		if err != nil {
			st.Detail = "Could not check login state: " + err.Error()
		} else {
			st.LoggedIn = auth.LoggedIn
			st.AuthMethod = auth.AuthMethod
			st.Email = auth.Email
			switch {
			case st.LoggedIn:
				st.Detail = "Calls use your Claude subscription (no API credits). Subject to the plan's usage limits."
			case os.Getenv("CLAUDE_CODE_OAUTH_TOKEN") != "":
				st.Detail = "CLAUDE_CODE_OAUTH_TOKEN is set but the CLI reports it is not logged in — the token may be expired or invalid. Generate a new one with `claude setup-token`."
			default:
				st.Detail = "Not logged in. On the server run `claude setup-token`, put the token in .env as CLAUDE_CODE_OAUTH_TOKEN and recreate the container."
			}
		}
	}
	if ctx.Err() != nil {
		// The request went away in mid-probe; what it found is not a
		// finding about the CLI.
		return st
	}
	personalStatusCache.mu.Lock()
	personalStatusCache.val = st
	personalStatusCache.at = time.Now()
	personalStatusCache.last = true
	personalStatusCache.mu.Unlock()
	return st
}

// ---- HTTP handlers ------------------------------------------------------------

// getLLMSettingsHandler handles GET /api/llm-settings: current selection, what is
// active, the model catalog and per-mode readiness. ?refresh=true re-probes the
// CLI instead of using the cached status.
func (app *App) getLLMSettingsHandler(c *gin.Context) {
	settings, active := app.currentLLMState()
	refresh := c.Query("refresh") == "true" || c.Query("refresh") == "1"
	c.JSON(http.StatusOK, gin.H{
		"settings": settings,
		"active":   active,
		"catalog":  llmModelCatalog(),
		"status": gin.H{
			"api":      apiLLMStatus(),
			"personal": personalLLMStatus(c.Request.Context(), refresh),
		},
	})
}

// updateLLMSettingsHandler handles PUT /api/llm-settings. The body is a full
// LLMSettings object. Providers are built and the selection is saved before
// the swap, so an error means nothing changed: not the running providers, not
// the selection in memory and not the file.
func (app *App) updateLLMSettingsHandler(c *gin.Context) {
	var s LLMSettings
	if err := c.ShouldBindJSON(&s); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request payload: " + err.Error()})
		return
	}
	active, err := app.applyLLMSettings(s, true)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, errLLMSettingsNotSaved) {
			status = http.StatusInternalServerError
		}
		c.JSON(status, gin.H{"error": err.Error()})
		return
	}
	// The login state may matter more now; drop the cache so the next GET re-probes.
	invalidatePersonalStatus()

	label := "API credits"
	if active.Mode == LLMModePersonal {
		label = "personal account"
	}
	c.JSON(http.StatusOK, gin.H{
		"message":  fmt.Sprintf("Switched to %s: classification %s, OCR %s", label, active.TextModel, active.VisionModel),
		"settings": s,
		"active":   active,
	})
}

// llmConnectionTest lets one connection test run at a time. A test uses the
// same resources as the pipeline (for the personal account, one of the few
// CLI process slots), so tests that pile up behind a stuck one must not be
// able to take them all.
var llmConnectionTest sync.Mutex

// llmConnectionTestTimeout bounds one connection test.
const llmConnectionTestTimeout = 3 * time.Minute

// testLLMSettingsHandler handles POST /api/llm-settings/test. It builds a
// throwaway classification LLM for the requested mode/model and sends one tiny
// prompt, so a mode can be verified (credentials, model name, CLI login) before
// it is applied. The running configuration is not touched and no lock of the
// pipeline is held: documents keep being processed while a test runs, even a
// stuck one. A second test while one is running is refused.
func (app *App) testLLMSettingsHandler(c *gin.Context) {
	var body struct {
		Mode  LLMMode `json:"mode"`
		Model string  `json:"model"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "Invalid request payload: " + err.Error()})
		return
	}
	probe := LLMSettings{Mode: body.Mode}
	switch body.Mode {
	case LLMModeAPI:
		probe.API = LLMModeConfig{TextModel: body.Model, VisionModel: body.Model}
	case LLMModePersonal:
		probe.Personal = LLMModeConfig{TextModel: body.Model, VisionModel: body.Model}
	}
	r, err := resolveLLMSettings(probe)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": err.Error()})
		return
	}
	if r.TextProvider == "claudecode" {
		if _, err := claudecode.LookPath(); err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"ok": false, "error": "Claude Code CLI not found in the container"})
			return
		}
	}
	llm, err := buildTextLLM(r.TextProvider, r.TextModel)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"ok": false, "error": err.Error()})
		return
	}

	if !llmConnectionTest.TryLock() {
		c.JSON(http.StatusTooManyRequests, gin.H{"ok": false, "error": "A connection test is already running. Wait for it to finish."})
		return
	}
	defer llmConnectionTest.Unlock()

	ctx, cancel := context.WithTimeout(c.Request.Context(), llmConnectionTestTimeout)
	defer cancel()
	start := time.Now()
	reply, err := llms.GenerateFromSinglePrompt(ctx, llm, "Connection test from paperless-gpt. Reply with exactly the single word: OK")
	latency := time.Since(start).Milliseconds()
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"ok": false, "error": err.Error(), "latency_ms": latency})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"ok":         true,
		"latency_ms": latency,
		"reply":      strings.TrimSpace(reply),
		"provider":   r.TextProvider,
		"model":      r.TextModel,
	})
}
