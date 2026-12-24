package bridge

import (
	"log/slog"

	"github.com/trick77/ship/kit/logging"

	"github.com/trick77/relume-tv/internal/translate"
)

// TurnOffControlled turns the TV-controlled Ambilight bulbs off. It is used both when
// relume-tv restarts/shuts down (the TV's REST control session drops, so those lights
// would otherwise stay frozen on their last Ambilight color until the TV reconnects)
// and when the TV goes idle (it just stops sending its REST writes — there is no off
// signal). targetUUIDs are the Hue Bridge Pro light UUIDs the TV is currently driving
// (ControlledSet.Current); ONLY those are touched, never the rest of the home. With no
// target UUIDs (the Ambilight set is not known yet — e.g. a first start before the TV
// has driven any light) it is a no-op rather than turning off the whole home. It uses
// its own client and runs synchronously. reason labels the warnings for the caller.
func TurnOffControlled(client proClient, log *slog.Logger, reason string, targetUUIDs []string) {
	if len(targetUUIDs) == 0 {
		if log != nil {
			log.Info("no controlled Ambilight lights known yet, turning none off", "reason", reason)
		}
		return
	}

	off := translate.StateV1ToV2(map[string]any{"on": false})
	for _, uuid := range targetUUIDs {
		if err := client.SetLight(uuid, off); err != nil && log != nil {
			log.Warn("turning light off failed", "reason", reason, "light_uuid", uuid, logging.Err(err))
		}
	}
}
