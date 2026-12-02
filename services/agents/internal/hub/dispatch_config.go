package hub

import (
	"encoding/json"
	"errors"
	"log/slog"

	"github.com/dokipen/claude-cadence/services/agents/internal/config"
)

// SetConfigPath sets the config file path that writeConfig and revertConfig
// operate on. Empty (the default) disables both methods; main.go sets it only
// when hub.allow_config_write is true.
func (d *Dispatcher) SetConfigPath(path string) {
	d.configMu.Lock()
	defer d.configMu.Unlock()
	d.configPath = path
}

type writeConfigParams struct {
	// Config is the full config in the shape of the redacted config report
	// (keys are the yaml tags). "[REDACTED]" values keep the stored secret.
	Config json.RawMessage `json:"config"`
}

type configWriteResult struct {
	OK              bool `json:"ok"`
	BackupCreated   bool `json:"backup_created"`
	RestartRequired bool `json:"restart_required"`
	// Config is the redacted view of the config now on disk, for the hub's
	// audit diff. Raw secrets never leave agentd.
	Config map[string]any `json:"config"`
}

// WriteConfig handles the writeConfig JSON-RPC method: validate the submitted
// config, resolve redacted secrets against the stored config, and atomically
// replace the config file, keeping the previous one as a backup. Takes effect
// on the next agentd restart. Params and config contents are never logged.
func (d *Dispatcher) WriteConfig(params json.RawMessage) (json.RawMessage, *rpcError) {
	var p writeConfigParams
	if err := json.Unmarshal(params, &p); err != nil || len(p.Config) == 0 || string(p.Config) == "null" {
		slog.Warn("config write rejected", "method", "writeConfig", "reason", "invalid parameters")
		return nil, &rpcError{Code: rpcErrInvalidArgument, Message: "invalid parameters: config object required"}
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(p.Config, &obj); err != nil {
		slog.Warn("config write rejected", "method", "writeConfig", "reason", "config is not an object")
		return nil, &rpcError{Code: rpcErrInvalidArgument, Message: "invalid parameters: config must be a JSON object"}
	}

	d.configMu.Lock()
	defer d.configMu.Unlock()
	if d.configPath == "" {
		return nil, &rpcError{Code: rpcErrFailedPrecondition, Message: "remote config writes are disabled on this agentd (set hub.allow_config_write: true in its config)"}
	}
	res, err := config.Write(d.configPath, p.Config)
	return configWriteResponse("writeConfig", res, err)
}

// RevertConfig handles the revertConfig JSON-RPC method: restore the config
// backup kept by the last write (the replaced config becomes the new backup).
func (d *Dispatcher) RevertConfig(_ json.RawMessage) (json.RawMessage, *rpcError) {
	d.configMu.Lock()
	defer d.configMu.Unlock()
	if d.configPath == "" {
		return nil, &rpcError{Code: rpcErrFailedPrecondition, Message: "remote config writes are disabled on this agentd (set hub.allow_config_write: true in its config)"}
	}
	res, err := config.Revert(d.configPath)
	return configWriteResponse("revertConfig", res, err)
}

// configWriteResponse maps a config.Write/Revert outcome to an RPC result.
// Logs carry only the method and outcome; ValidationError messages are safe
// to return to the caller but are not logged, since they may name fields.
func configWriteResponse(method string, res *config.WriteResult, err error) (json.RawMessage, *rpcError) {
	var verr *config.ValidationError
	switch {
	case err == nil:
		slog.Info("config written", "method", method, "backup_created", res.BackupCreated)
		return marshalResult(configWriteResult{
			OK:              true,
			BackupCreated:   res.BackupCreated,
			RestartRequired: true,
			Config:          res.Config.Redacted(),
		})
	case errors.As(err, &verr):
		slog.Warn("config write rejected", "method", method, "reason", "validation failed")
		return nil, &rpcError{Code: rpcErrInvalidArgument, Message: verr.Error()}
	case errors.Is(err, config.ErrNoBackup):
		slog.Warn("config write rejected", "method", method, "reason", "no backup")
		return nil, &rpcError{Code: rpcErrNotFound, Message: err.Error()}
	default:
		slog.Error("config write failed", "method", method, "error", err)
		return nil, &rpcError{Code: rpcErrInternal, Message: "failed to write config"}
	}
}
