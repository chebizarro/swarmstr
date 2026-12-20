package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	nostruntime "metiq/internal/nostr/runtime"
	"metiq/internal/plugins/installer"
	"metiq/internal/skills"
	"metiq/internal/store/state"
)

func sessionSkillLibrary(store *state.SessionStore) skills.Library {
	if store == nil || store.Path() == "" {
		return skills.Library{}
	}
	return skills.Library{Root: filepath.Join(filepath.Dir(store.Path()), "skill-library")}
}

func skillLibraryPolicy(ctx context.Context, slug, stage string, rec skills.InstallRecord) error {
	command, configured := os.LookupEnv(installer.SkillInstallPolicyEnv)
	if !configured {
		return nil
	}
	return installer.CheckSkillInstallPolicy(ctx, command, installer.SkillInstallPolicyRequest{TargetName: slug, SourcePath: stage, Operation: "ingest", Provenance: rec})
}

func (h controlRPCHandler) handleSkillLibrary(ctx context.Context, in nostruntime.ControlRPCInbound, method string, cfg state.ConfigDoc) (nostruntime.ControlRPCResult, error) {
	fields, err := methods.DecodeSkillLibraryParams(method, in.Params)
	if err != nil {
		return nostruntime.ControlRPCResult{}, err
	}
	p, err := authenticatedGatewayOperator(ctx)
	if err != nil {
		return nostruntime.ControlRPCResult{}, err
	}
	actor := skills.LibraryActor{Profile: p.PubKey, Admin: slices.Contains(p.Scopes, protocol.MethodScopeOperatorAdmin), Authority: func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if h.deps.userProfiles == nil || p.PubKey == "" {
			return fmt.Errorf("forbidden: a skill library profile is needed")
		}
		profile, err := h.deps.userProfiles.Get(p.PubKey)
		if err != nil || profile.MergedInto != nil {
			return fmt.Errorf("forbidden: skill library profile unavailable")
		}
		return nil
	}}
	if err := actor.Authority(); err != nil {
		return nostruntime.ControlRPCResult{}, err
	}
	store := h.deps.sessionStore
	library := sessionSkillLibrary(store)
	if library.Root == "" || h.deps.docsRepo == nil {
		return nostruntime.ControlRPCResult{}, fmt.Errorf("skill library unavailable")
	}
	str := func(k string) string { var value string; _ = json.Unmarshal(fields[k], &value); return value }
	session, id, revision := str("sessionKey"), str("skillId"), str("revision")
	checkSession := func(fn func(state.SessionEntry) error) error {
		return h.deps.sessionCoordinator.WithSessionReadAccess(ctx, session, sessionCollabActor(ctx), func() error {
			entry, ok := store.Get(session)
			if !ok || entry.SessionID == "" {
				return state.ErrNotFound
			}
			d, err := h.deps.docsRepo.GetSession(ctx, session)
			if err != nil || boolMeta(d.Meta, "deleted") || boolMeta(d.Meta, "incognito") {
				return state.ErrNotFound
			}
			current, err := store.WithSessionID(session, entry.SessionID, fn)
			if !current && err == nil {
				return state.ErrNotFound
			}
			return err
		})
	}
	var out any
	switch method {
	case methods.MethodSkillsLibraryList:
		entries, e := library.List(actor, str("scope"))
		if e != nil {
			return nostruntime.ControlRPCResult{}, e
		}
		result := map[string]any{"entries": entries, "profileId": actor.Profile, "multipleProfiles": len(h.deps.userProfiles.List()) > 1,
			"defaultTarget": "personal", "canManageWorkspace": actor.Admin, "defaultSelectionLimit": 64}
		if session != "" {
			err = checkSession(func(entry state.SessionEntry) error {
				selected, err := library.Selections(actor, entry.SkillLibrarySelections)
				if err != nil {
					return err
				}
				all, err := library.List(actor, "all")
				if err != nil {
					return err
				}
				attachable := make([]skills.LibraryEntry, 0, len(all))
				for _, e := range all {
					if e.Enabled && !slices.ContainsFunc(entry.SkillLibrarySelections, func(s state.SkillLibrarySelection) bool { return s.SkillID == e.ID }) {
						attachable = append(attachable, e)
					}
				}
				result["session"] = map[string]any{"sessionKey": session, "selections": selected, "attachable": attachable}
				return nil
			})
		}
		out = result
	case methods.MethodSkillsLibraryRead:
		if session == "" {
			out, err = library.Read(actor, id, revision)
		} else {
			err = checkSession(func(entry state.SessionEntry) error {
				if !slices.ContainsFunc(entry.SkillLibrarySelections, func(s state.SkillLibrarySelection) bool { return s.SkillID == id && s.Revision == revision }) {
					return fmt.Errorf("forbidden: session read needs an exact selected skill and revision")
				}
				var e error
				out, e = library.Read(actor, id, revision)
				return e
			})
		}
	case methods.MethodSkillsLibrarySave:
		var req skills.LibrarySaveRequest
		if err = json.Unmarshal(in.Params, &req); err == nil {
			out, err = library.Save(withGatewaySkillWarning(ctx), actor, req, skillLibraryPolicy)
		}
	case methods.MethodSkillsLibraryMutate:
		out, err = library.Mutate(ctx, actor, id, str("expectedRevision"), str("action"), revision)
	case methods.MethodSkillsLibraryActivate:
		err = h.deps.sessionCoordinator.WithSessionWriteAccess(ctx, session, sessionCollabActor(ctx), func() error {
			entry, ok := store.Get(session)
			if !ok || entry.SessionID == "" {
				return state.ErrNotFound
			}
			d, err := h.deps.docsRepo.GetSession(ctx, session)
			if err != nil || boolMeta(d.Meta, "deleted") || boolMeta(d.Meta, "incognito") {
				return state.ErrNotFound
			}
			return store.UpdateSkillLibrarySelections(session, entry.SessionID, func(current []state.SkillLibrarySelection) ([]state.SkillLibrarySelection, error) {
				next, selection, err := library.ChangeSelections(actor, current, str("action"), id, revision)
				if err != nil {
					return nil, err
				}
				out = map[string]any{"sessionKey": session, "selections": selection, "sessionActivation": "next-turn"}
				return next, ctx.Err()
			})
		})
	case methods.MethodSkillsLibraryImport:
		var source struct{ Slug, Version string }
		if err = json.Unmarshal(fields["source"], &source); err != nil {
			break
		}
		pins := asStringMap(asStringMap(cfg.Extra["skills"])["libraryImports"])
		pin := asStringMap(pins[source.Slug])
		version := stringField(pin, "version")
		if version == "" || (source.Version != "" && source.Version != version) {
			return nostruntime.ControlRPCResult{}, fmt.Errorf("invalid request: skill source release is not pinned by the operator")
		}
		if err = os.MkdirAll(library.Root, 0700); err != nil {
			break
		}
		var stage string
		stage, err = os.MkdirTemp(library.Root, ".import-")
		if err != nil {
			break
		}
		defer os.RemoveAll(stage)
		_, err = installer.InstallSkill(ctx, installer.SkillSource{
			Kind: "clawhub", Origin: stringField(pin, "origin"), Name: source.Slug, Revision: version, Digest: stringField(pin, "sha256"),
			MirrorDir: stringField(pin, "mirrorDir"),
		}, stage)
		if err != nil {
			return nostruntime.ControlRPCResult{}, fmt.Errorf("skill import failed verification")
		}
		out, err = library.ImportVerified(withGatewaySkillWarning(ctx), actor, str("slug"), filepath.Join(stage, source.Slug), skillLibraryPolicy)
	case methods.MethodSkillsLibraryUpload:
		var req skills.LibraryUploadRequest
		if err = json.Unmarshal(in.Params, &req); err == nil {
			out, err = library.Upload(withGatewaySkillWarning(ctx), actor, req, skillLibraryPolicy)
		}
	default:
		err = fmt.Errorf("invalid %s", strings.TrimSpace(method))
	}
	return nostruntime.ControlRPCResult{Result: out}, err
}
