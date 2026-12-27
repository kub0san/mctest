package project

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"mctest/internal/daemon/auth"
	"mctest/internal/fsutil"
	"mctest/internal/instance"
	"mctest/internal/provision"
)

// Deploy installs a built jar into an instance: provenance and bytecode checks,
// atomic replace with a .bak, full restart, required plugin enable
// verification, and rollback on failure. The principal comes from ctx; the
// instance service enforces ownership (FORBIDDEN_OWNER/FORBIDDEN_SCOPE).
func (p *Projects) Deploy(ctx context.Context, instanceID, jarPath string) error {
	if p.Lifecycle == nil {
		return auth.Coded("INVALID_STATE", "instance service is not configured")
	}
	inst, err := p.Lifecycle.Get(ctx, instanceID)
	if err != nil {
		return err
	}

	jar, wantSHA, err := p.resolveDeployJar(ctx, jarPath)
	if err != nil {
		return err
	}
	if afterResolveDeployJar != nil {
		afterResolveDeployJar()
	}

	major, err := p.instanceRuntimeMajor(inst)
	if err != nil {
		return err
	}

	pluginsDir := filepath.Join(inst.WorkingDir(p.DataRoot), "plugins")
	if err := os.MkdirAll(pluginsDir, 0o755); err != nil {
		return err
	}
	// Copy once into a temp file and verify + scan THOSE bytes (#66): hashing,
	// scanning and installing three separate opens of jarPath let a writer swap
	// the file after verification and bypass both provenance and the floor.
	tmp := filepath.Join(pluginsDir, ".deploy-"+newID()+".tmp")
	if err := copyFileSync(jar, tmp); err != nil {
		os.Remove(tmp)
		return err
	}
	gotSHA, err := fileSHA256(tmp)
	if err != nil {
		os.Remove(tmp)
		return err
	}
	if gotSHA != wantSHA {
		os.Remove(tmp)
		return auth.Coded("FORBIDDEN_PATH", "jar %s changed during deploy (sha256 %s, expected %s)", jarPath, gotSHA, wantSHA)
	}
	maxMajor, err := provision.EffectiveMaxClassMajor(tmp, major)
	if err != nil {
		os.Remove(tmp)
		return auth.Coded("BYTECODE_INCOMPATIBLE", "scan %s: %v", jar, err)
	}
	if !provision.Compatible(maxMajor, major) {
		os.Remove(tmp)
		return auth.Coded("BYTECODE_INCOMPATIBLE",
			"jar %s needs class major %d, Java %d supports at most %d", jar, maxMajor, major, major+44)
	}

	// The plugin name comes from the jar's plugin.yml/paper-plugin.yml, never
	// the file name (custom jars are cached as <sha256>.jar). The target is
	// <plugin>.jar so deploys replace the existing plugin instead of adding a
	// content-addressed copy. Read it from the verified temp copy.
	pluginName := jarPluginName(tmp)
	if pluginName == "" {
		pluginName = strings.TrimSuffix(filepath.Base(jar), filepath.Ext(jar))
	}
	target := pluginTarget(pluginsDir, pluginName+".jar")
	bak := target + ".bak"

	bakRefID := instanceID + "/" + filepath.Base(target)
	hadPrev := false
	if _, err := os.Stat(target); err == nil {
		hadPrev = true
		if err := os.Remove(bak); err != nil && !errors.Is(err, os.ErrNotExist) {
			os.Remove(tmp)
			return auth.Coded("DEPLOY_FAILED", "remove old backup failed")
		}
		// A superseded .bak must not keep pinning its artifact forever.
		if err := p.releaseRef("plugin_bak", bakRefID); err != nil {
			os.Remove(tmp)
			return err
		}
		if err := p.rename(target, bak); err != nil {
			os.Remove(tmp)
			return auth.Coded("DEPLOY_FAILED", "move previous jar %s to %s failed", filepath.Base(target), filepath.Base(bak))
		}
		if bakSum, err := fileSHA256(bak); err == nil {
			if err := p.recordRef(bakSum, "plugin_bak", bakRefID); err != nil {
				_ = p.rename(bak, target)
				os.Remove(tmp)
				return err
			}
		}
	}
	if err := p.rename(tmp, target); err != nil {
		os.Remove(tmp)
		if hadPrev {
			_ = p.rename(bak, target)
		}
		return auth.Coded("DEPLOY_FAILED", "install %s failed", filepath.Base(target))
	}

	if err := p.restartAndVerify(ctx, inst, pluginName); err != nil {
		return p.rollback(ctx, inst, target, bak, bakRefID, hadPrev, err)
	}
	// Verified success: the rollback window is over, so the .bak and the
	// artifact ref that kept it in the cache are dead.
	if err := os.Remove(bak); err != nil && !errors.Is(err, os.ErrNotExist) {
		return auth.Coded("DEPLOY_FAILED", "deployed but removing backup %s failed: %v", filepath.Base(bak), err)
	}
	return p.releaseRef("plugin_bak", bakRefID)
}

// afterResolveDeployJar is a test seam to swap the source jar between
// provenance resolution and the single verified copy (#66). Nil in production.
var afterResolveDeployJar func()

// resolveDeployJar accepts only a jar whose sha256 is a recorded build output,
// or one the approved custom-JAR route copies into the cache. It returns the
// path to copy and the verified sha256 the copied bytes must still match (#66).
// Agents without allow_build may only deploy recorded build artifacts, not an
// arbitrary jar under an approved root (#63).
func (p *Projects) resolveDeployJar(ctx context.Context, jarPath string) (string, string, error) {
	canon, err := fsutil.CanonicalPath(jarPath)
	if err != nil {
		return "", "", auth.Coded("FORBIDDEN_PATH", "%v", err)
	}
	if fi, err := os.Stat(canon); err != nil || fi.IsDir() {
		return "", "", auth.Coded("FORBIDDEN_PATH", "%s is not a readable file", jarPath)
	}
	sum, err := fileSHA256(canon)
	if err != nil {
		return "", "", err
	}
	ok, err := p.artifactRecorded(ctx, sum)
	if err != nil {
		return "", "", err
	}
	if ok {
		return canon, sum, nil
	}
	if principal, has := auth.PrincipalFrom(ctx); has && !principal.Internal && principal.Class == "agent" && !principal.AllowBuild {
		return "", "", auth.Coded("FORBIDDEN_SCOPE",
			"agent %s cannot deploy a custom jar while allow_build is false; only recorded build artifacts may be deployed", principal.CredentialID)
	}
	if p.CacheDir != "" && len(p.ApprovedRoots) > 0 {
		resolved, rerr := provision.ResolveCustomJar(canon, p.ApprovedRoots, p.CacheDir)
		if rerr != nil {
			return "", "", auth.Coded("FORBIDDEN_PATH",
				"jar %s is not a recorded build output and the custom-JAR route rejected it: %v", canon, rerr)
		}
		return resolved, sum, nil
	}
	return "", "", auth.Coded("FORBIDDEN_PATH", "jar %s (sha256 %s) was not produced by a registered build", canon, sum)
}

// jarPluginName reads the plugin's declared name from plugin.yml or
// paper-plugin.yml, so a jar cached as <sha256>.jar still deploys to
// <plugin>.jar and verifies against the right plugin.
func jarPluginName(jar string) string {
	z, err := zip.OpenReader(jar)
	if err != nil {
		return ""
	}
	defer z.Close()
	for _, f := range z.File {
		if f.Name != "plugin.yml" && f.Name != "paper-plugin.yml" {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			continue
		}
		data, rerr := io.ReadAll(io.LimitReader(rc, 64<<10))
		_ = rc.Close()
		if rerr != nil {
			continue
		}
		if name, ok := yamlNameField(data); ok {
			return name
		}
	}
	return ""
}

// yamlNameField extracts the first top-level `name:` value (quotes stripped).
func yamlNameField(data []byte) (string, bool) {
	for _, line := range strings.Split(string(data), "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "name:") {
			continue
		}
		value := strings.TrimSpace(strings.TrimPrefix(trimmed, "name:"))
		value = strings.Trim(value, "\"'")
		if value != "" {
			return value, true
		}
	}
	return "", false
}

// pluginTarget returns the existing jar for the same plugin name (so a rename
// replaces instead of duplicating), else a stable <plugin>.jar path.
func pluginTarget(pluginsDir, jarBase string) string {
	name := instance.NormalizePluginName(strings.TrimSuffix(jarBase, filepath.Ext(jarBase)))
	entries, _ := os.ReadDir(pluginsDir)
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".jar") {
			continue
		}
		if instance.NormalizePluginName(strings.TrimSuffix(e.Name(), filepath.Ext(e.Name()))) == name {
			return filepath.Join(pluginsDir, e.Name())
		}
	}
	if name == "" {
		name = strings.TrimSuffix(jarBase, filepath.Ext(jarBase))
	}
	return filepath.Join(pluginsDir, name+".jar")
}

// instanceRuntimeMajor is the instance's Java major for the bytecode floor.
// It is the major the instance itself needs (its server jar's bytecode floor,
// at least 21), never the highest installed JDK: a newer JDK in the cache must
// not make a jar pass that the instance cannot run.
func (p *Projects) instanceRuntimeMajor(inst instance.Instance) (int, error) {
	if p.RuntimeMajor != nil {
		return p.RuntimeMajor(inst)
	}
	major := provision.RequiredJavaMajor(filepath.Join(inst.WorkingDir(p.DataRoot), "server.jar"), 21)
	if p.Java != nil {
		if _, err := p.Java.Resolve(major); err != nil {
			return 0, err
		}
	}
	return major, nil
}

func (p *Projects) restartAndVerify(ctx context.Context, inst instance.Instance, pluginName string) error {
	// Mark the log BEFORE the restart so the assessment only reads lines from
	// the fresh boot, never stale evidence.
	spawn, markErr := instance.MarkLog(inst)
	if err := p.restart(ctx, inst.ID); err != nil {
		return err
	}
	if p.VerifyEnabled != nil {
		return p.VerifyEnabled(ctx, inst, pluginName)
	}
	return p.assessPlugin(ctx, inst, pluginName, spawn, markErr)
}

// restart performs the full restart (never a plugin hot-reload).
func (p *Projects) restart(ctx context.Context, instanceID string) error {
	var op instance.Operation
	var err error
	if p.Restart != nil {
		op, err = p.Restart(ctx, instanceID)
	} else if p.Lifecycle != nil {
		op, err = p.Lifecycle.Restart(ctx, instanceID)
	} else {
		return auth.Coded("INVALID_STATE", "instance service is not configured")
	}
	if err != nil {
		return err
	}
	if op.State == instance.OpFailed {
		msg := "restart failed"
		if op.Error != nil {
			msg = op.Error.Code + ": " + op.Error.Message
		}
		return auth.Coded("DEPLOY_RESTART_FAILED", "%s", msg)
	}
	return nil
}

// assessPlugin runs a real readiness assessment over the log produced after the
// restart and requires enable evidence for the deployed plugin. It never reads
// the last readiness record: that would be stale for an existing plugin and
// absent for a new one.
func (p *Projects) assessPlugin(ctx context.Context, inst instance.Instance, pluginName string, spawn instance.LogMark, markErr error) error {
	if markErr != nil {
		return auth.Coded("PLUGIN_VERIFY_FAILED", "cannot verify plugin %s enabled: cannot mark the server log: %v", pluginName, markErr)
	}
	cfg := p.ReadinessConfig
	cfg.Plugins = append([]instance.PluginSpec{{Name: pluginName, Category: instance.Required}}, cfg.Plugins...)
	if cfg.StartupTimeout <= 0 {
		cfg.StartupTimeout = 3 * time.Minute
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = 250 * time.Millisecond
	}
	rd := instance.NewReadiness(cfg)
	if p.Lifecycle != nil {
		if proc, ok := p.Lifecycle.Process(inst.ID); ok {
			rd.Alive = func() bool { return p.Lifecycle.HasProcess(inst.ID) }
			if c, ok := proc.(interface{ ConsoleWrite(string) error }); ok {
				rd.Console = c.ConsoleWrite
			}
		}
	}
	if _, err := rd.Assess(ctx, inst, spawn); err != nil {
		if auth.CodeOf(err) == "READINESS_FAILED" {
			return auth.Coded("PLUGIN_NOT_ENABLED", "plugin %s did not enable: %v", pluginName, err)
		}
		return auth.Coded("PLUGIN_VERIFY_FAILED", "cannot verify plugin %s enabled after restart: %v", pluginName, err)
	}
	return nil
}

// rollback restores the previous state after a failed deploy. A rollback that
// cannot complete is reported as DEPLOY_ROLLBACK_FAILED with exact paths and
// the instance state, never hidden.
func (p *Projects) rollback(ctx context.Context, inst instance.Instance, target, bak, bakRefID string, hadPrev bool, cause error) error {
	if hadPrev {
		if err := p.rename(bak, target); err != nil {
			return p.rollbackFailed(ctx, inst, target, bak, cause, err)
		}
		if err := p.restart(ctx, inst.ID); err != nil {
			return p.rollbackFailed(ctx, inst, target, bak, cause, err)
		}
		// The .bak was renamed back: its artifact ref is no longer needed.
		if err := p.releaseRef("plugin_bak", bakRefID); err != nil {
			return fmt.Errorf("%w (release .bak ref: %v)", cause, err)
		}
		return cause
	}
	if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
		return p.rollbackFailed(ctx, inst, target, bak, cause, err)
	}
	if err := p.restart(ctx, inst.ID); err != nil {
		return p.rollbackFailed(ctx, inst, target, bak, cause, err)
	}
	return cause
}

func (p *Projects) rollbackFailed(ctx context.Context, inst instance.Instance, target, bak string, cause, rbErr error) error {
	state := string(inst.State)
	if p.DB != nil {
		var s string
		if err := p.DB.QueryRowContext(ctx, `SELECT state FROM instances WHERE id = ?`, inst.ID).Scan(&s); err == nil {
			state = s
		}
	}
	return auth.Coded("DEPLOY_ROLLBACK_FAILED",
		"deploy of %s failed (%v); rollback (backup %s) also failed (%v); instance %s is %s",
		target, cause, bak, rbErr, inst.ID, state)
}

func (p *Projects) rename(oldpath, newpath string) error {
	if p.Rename != nil {
		return p.Rename(oldpath, newpath)
	}
	return os.Rename(oldpath, newpath)
}

// recordRef records that the .bak artifact is still needed.
func (p *Projects) recordRef(sha, refType, refID string) error {
	if p.Refs == nil || p.DB == nil {
		return nil
	}
	tx, err := p.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := p.Refs.Add(tx, sha, refType, refID); err != nil {
		return err
	}
	return tx.Commit()
}

// releaseRef drops the artifact ref of a .bak that no longer exists.
func (p *Projects) releaseRef(refType, refID string) error {
	if p.Refs == nil || p.DB == nil {
		return nil
	}
	tx, err := p.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := p.Refs.Remove(tx, refType, refID); err != nil {
		return err
	}
	return tx.Commit()
}

// copyFileSync copies src to a new dst and flushes it before the atomic rename.
func copyFileSync(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return fmt.Errorf("copy %s to %s: %w", src, dst, err)
	}
	if err := out.Sync(); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
