package app

import "agent-overflow/internal/soundlib"

// GetSoundFiles returns every custom notification cue in
// <configDir>/sounds: the directory it lives in, each validated cue as
// base64 WAV bytes, and the reasons any file could not be used.
//
// The library belongs to the BACKEND HOST, not to a screen: a cue is a file
// on the machine the notification gate runs on, and every screen attached to
// that machine picks from the same list. That is why this is one settings-read
// RPC routed home rather than a frontend-local asset library like themes and
// working sprites, whose selection is per client.
//
// Every file is re-validated on every call (internal/soundlib). The error
// return covers service construction only (no writable config path);
// per-file problems are Warnings on the result — user-facing state, not log
// entries.
//
//ao:scope settings:read
//ao:route home
func (a *App) GetSoundFiles() (soundlib.Files, error) {
	service, err := a.assetLibraryService().Sounds()
	if err != nil {
		return soundlib.Files{}, err
	}
	return service.Files(), nil
}

// PutSoundFile stores one custom cue under a new id.
//
// The WAV arrives ALREADY RENDERED by the frontend: the browser decoded
// whatever the user picked with the engine's own sandboxed decoder, mixed it
// to mono, resampled it and encoded the canonical file. Nothing the user
// supplied is stored as supplied. This side does not trust that pipeline
// either — soundlib.Put validates the bytes structurally before they are
// written, and the listing validates them again on every read.
//
// settings:write rather than host: the library is shared configuration for
// the backend machine, the same class as the settings keys that name a cue,
// and a paired device editing it is editing a list it can also see.
//
//ao:scope settings:write
//ao:route home
func (a *App) PutSoundFile(id string, wavBase64 string) error {
	return a.assetLibraryService().PutSound(id, wavBase64)
}

// DeleteSoundFile removes one custom cue.
//
// A settings key still naming the deleted cue is deliberately left alone.
// The player falls back to that event's default cue and says so, which is
// recoverable; rewriting three device-tier keys across every screen attached
// to this backend, from a delete on one of them, is not.
//
//ao:scope settings:write
//ao:route home
func (a *App) DeleteSoundFile(id string) error {
	return a.assetLibraryService().DeleteSound(id)
}
