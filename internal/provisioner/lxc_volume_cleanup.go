package provisioner

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/jellydator/ttlcache/v3"
	"github.com/luthermonson/go-proxmox"

	"github.com/jeffresc/actions-runner-scaleset-proxmox/internal/tags"
)

// Captured from the owned CT before destroy, never synthesized from a VMID
// discovered in storage. A receipt is process-local; a restart cannot cause a
// storage sweep or a delete with only a VMID as evidence.
type lxcVolumeCleanup struct {
	node    string
	volumes []lxcOwnedVolume
	upid    proxmox.UPID
	config  map[string]any
}
type lxcOwnedVolume struct {
	storage string
	id      string
}
type lxcStorageVolume struct {
	ID      string `json:"volid"`
	VMID    int    `json:"vmid"`
	Format  string `json:"format"`
	Content string `json:"content"`
}

var lxcMountKey = regexp.MustCompile("^((mp|unused)[0-9]+|rootfs)$")
var lxcCloneDiskID = regexp.MustCompile("^([A-Za-z][A-Za-z0-9_.-]*):vm-([0-9]+)-disk-[0-9]+$")

func sameLXCTeardownIdentity(a, b map[string]any) bool {
	for _, k := range []string{"hostname", "tags", "rootfs", "template", "protection"} {
		if fmt.Sprint(a[k]) != fmt.Sprint(b[k]) {
			return false
		}
	}
	return true
}

func (p *pmox) captureLXCVolumes(vm *VM, cfg map[string]any) []lxcOwnedVolume {
	tagText, _ := cfg["tags"].(string)
	if vm.VMID < p.cfg.VMIDRange.Min || vm.VMID > p.cfg.VMIDRange.Max ||
		!tags.IsOwnedBy(tagText, p.scaleSetName) ||
		isLXCProtectedValue(cfg["template"]) || isLXCProtectedValue(cfg["protection"]) {
		return nil
	}
	allowed := map[string]bool{p.cfg.Storage.Disk: true}
	// Linked clones stay on their template's actual disk storage, which
	// can differ from the configured full-clone target. The rootfs in
	// the positively owned CT is the source of truth for that pool.
	root, _ := cfg["rootfs"].(string)
	rootID, _, _ := strings.Cut(root, ",")
	if match := lxcCloneDiskID.FindStringSubmatch(strings.TrimPrefix(rootID, "volume=")); len(match) != 0 && match[2] == fmt.Sprint(vm.VMID) {
		allowed[match[1]] = true
	}
	for _, profile := range p.profiles {
		if profile.Storage != "" {
			allowed[profile.Storage] = true
		}
	}
	var out []lxcOwnedVolume
	seen := map[string]bool{}
	for k, v := range cfg {
		if !lxcMountKey.MatchString(k) {
			continue
		}
		s, _ := v.(string)
		id, _, _ := strings.Cut(s, ",")
		id = strings.TrimPrefix(id, "volume=")
		match := lxcCloneDiskID.FindStringSubmatch(id)
		if len(match) == 0 || match[2] != fmt.Sprint(vm.VMID) || !allowed[match[1]] || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, lxcOwnedVolume{storage: match[1], id: id})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].id < out[j].id })
	return out
}

func isLXCProtectedValue(v any) bool {
	switch fmt.Sprint(v) {
	case "<nil>", "", "false", "0":
		return false
	default:
		return true
	}
}

func (p *pmox) lxcVolumeExists(ctx context.Context, vm *VM, v lxcOwnedVolume) (bool, error) {
	path := fmt.Sprintf("/nodes/%s/storage/%s/content?vmid=%d", url.PathEscape(vm.Node), url.PathEscape(v.storage), vm.VMID)
	var got []lxcStorageVolume
	if err := p.cli.Get(ctx, path, &got); err != nil {
		return false, fmt.Errorf("verify lxc volume %s inventory: %w", v.id, err)
	}
	for _, z := range got {
		if z.ID != v.id {
			continue
		}
		if z.VMID != vm.VMID || z.Format != "raw" || z.Content != "rootdir" {
			return false, fmt.Errorf("lxc volume %s is not confirmed as a raw container volume owned by %d", v.id, vm.VMID)
		}
		return true, nil
	}
	// PVE's storage list silently filters out volumes the caller cannot
	// see. A filtered empty list is not evidence of removal, especially
	// if destroying the CT removed its VM ACL.
	for _, path := range []string{"/storage/" + v.storage, fmt.Sprintf("/vms/%d", vm.VMID)} {
		var perms map[string]map[string]any
		if err := p.cli.Get(ctx, "/access/permissions?path="+url.QueryEscape(path), &perms); err != nil {
			return false, fmt.Errorf("cannot verify volume inventory visibility on %s: %w", path, err)
		}
		if path == "/storage/"+v.storage {
			if _, ok := perms[path]["Datastore.Allocate"]; ok {
				return false, nil
			}
			if _, ok := perms[path]["Datastore.Audit"]; !ok {
				break
			}
		} else if _, ok := perms[path]["VM.Config.Disk"]; ok {
			return false, nil
		}
	}
	return false, fmt.Errorf("cannot confirm removal of %s: Proxmox filters storage inventory for this credential", v.id)
}

func (p *pmox) lxcVolumeDeletionFence(ctx context.Context, vm *VM) error {
	var ct map[string]any
	if err := p.cli.Get(ctx, lxcPath(vm.Node, vm.VMID, "/config"), &ct); !isNotFound(err) {
		if err != nil {
			return fmt.Errorf("cannot verify ct %d is gone: %w", vm.VMID, err)
		}
		return fmt.Errorf("ct %d config is still present; refusing separate disk delete", vm.VMID)
	}
	var guests []struct {
		VMID int `json:"vmid"`
	}
	if err := p.cli.Get(ctx, "/cluster/resources?type=vm", &guests); err != nil {
		return fmt.Errorf("cannot check cluster for reused ct %d: %w", vm.VMID, err)
	}
	for _, g := range guests {
		if g.VMID == vm.VMID {
			return fmt.Errorf("guest ID %d still exists in cluster; refusing separate disk delete", vm.VMID)
		}
	}
	return nil
}

func (p *pmox) verifyLXCVolumesRemoved(ctx context.Context, vm *VM, receipt lxcVolumeCleanup) error {
	for _, v := range receipt.volumes {
		exists, err := p.lxcVolumeExists(ctx, vm, v)
		if err != nil {
			return err
		}
		if !exists {
			continue
		}
		if err := p.lxcVolumeDeletionFence(ctx, vm); err != nil {
			return err
		}
		// The PVE storage API still checks whether the volume can be freed.
		// Never force-remove or scan/delete other volumes sharing a VMID.
		path := fmt.Sprintf("/nodes/%s/storage/%s/content/%s", url.PathEscape(vm.Node), url.PathEscape(v.storage), url.PathEscape(v.id))
		var upid proxmox.UPID
		err = p.cli.DeleteWithParams(ctx, path, nil, &upid)
		if err == nil {
			if upid == "" {
				err = errors.New("storage delete returned no task ID")
			} else {
				err = awaitTask(ctx, proxmox.NewTask(upid, p.cli), 45)
			}
		}
		// Even an apparent failure may have freed the volume. Confirm by
		// the exact storage inventory, not by task text alone.
		exists, checkErr := p.lxcVolumeExists(ctx, vm, v)
		if checkErr != nil {
			return errors.Join(err, checkErr)
		}
		if exists {
			return fmt.Errorf("ct %d disk %s remains after destroy: %w", vm.VMID, v.id,
				errors.Join(err, errors.New("storage removal not verified")))
		}
		p.log.Info("reclaimed container disk left by Proxmox destroy", "vmid", vm.VMID, "volume", v.id)
	}
	p.lxcVolumeCleanup.Delete(vm.VMID)
	p.recentlyDestroyed.Set(vm.VMID, time.Now(), ttlcache.DefaultTTL)
	return nil
}
