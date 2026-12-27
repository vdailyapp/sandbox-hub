package main

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
)

// systemd delegates a subtree to the launcher. Keep the monitor in its own
// leaf so the service root can enable domain controllers for its children.
const parent = "/sys/fs/cgroup/system.slice/hub-sandbox.service"
const jails = store + "/jails/firecracker/"
const disks = store + "/disks/"

func controllers() error {
	data, err := os.ReadFile("/proc/self/cgroup")
	if err != nil || !strings.Contains(string(data), "0::/system.slice/hub-sandbox.service\n") {
		return fmt.Errorf("missing service delegation")
	}
	if err := os.Mkdir(parent+"/monitor", 0755); err != nil && !os.IsExist(err) {
		return err
	}
	if err := os.WriteFile(parent+"/monitor/cgroup.procs", []byte("0"), 0); err != nil {
		return err
	}
	return os.WriteFile(parent+"/cgroup.subtree_control", []byte("+memory +cpu +pids"), 0)
}

// The root-owned jail parent and cgroup are never writable by Firecracker.
// A populated group cannot be removed. Fail closed on any cleanup error.
func clean(id string) error {
	if err := os.Remove(parent + "/vm-" + id); err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := os.RemoveAll(jails + id); err != nil {
		return err
	}
	if err := os.Remove(disks + id + ".new"); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func vacuum() error {
	for _, dir := range []string{jails, disks} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return err
		}
	}
	// Only sweep our generated names. An earlier launcher may have died
	// between clone and exec. Never trust a PID file inside a jail.
	for _, dir := range []string{jails, parent, disks} {
		files, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, f := range files {
			name := f.Name()
			switch dir {
			case parent:
				name = strings.TrimPrefix(name, "vm-")
			case disks:
				if !strings.HasSuffix(name, ".new") {
					continue
				}
				name = strings.TrimSuffix(name, ".new")
			}
			if hex(name, 32) {
				if err := clean(name); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func group(id string) (*os.File, error) {
	path := parent + "/vm-" + id
	if err := os.Mkdir(path, 0755); err != nil {
		return nil, err
	}
	for file, value := range map[string]string{"cpu.max": "200000 100000", "memory.max": "2684354560", "memory.swap.max": "0", "pids.max": "64"} {
		if err := os.WriteFile(path+"/"+file, []byte(value), 0); err != nil {
			return nil, err
		}
	}
	return os.Open(path)
}

const config = `{
  "boot-source":{"kernel_image_path":"/kernel","boot_args":"console=ttyS0 reboot=k panic=1 pci=off root=/dev/vda ro init=/sbin/hub-init"},
  "machine-config":{"vcpu_count":2,"mem_size_mib":2048,"smt":false},
  "drives":[
    {"drive_id":"root","path_on_host":"/rootfs.ext4","is_root_device":true,"is_read_only":true},
    {"drive_id":"home","path_on_host":"/home.ext4","is_root_device":false,"is_read_only":false,"cache_type":"Writeback"}
  ],
  "rng":{},
  "vsock":{"guest_cid":3,"uds_path":"/vsock"}
}`

func jailer(dir, id string, uid int, grp *os.File) *exec.Cmd {
	user := strconv.Itoa(uid)
	cmd := exec.Command(dir+"/jailer", "--id", id, "--exec-file", dir+"/firecracker",
		"--chroot-base-dir", store+"/jails", "--uid", user, "--gid", user,
		"--resource-limit", "no-file=128", "--resource-limit", "fsize=8589934592",
		"--", "--no-api", "--config-file", "/config.json")
	cmd.Env = []string{}
	// clone3 enters the capped cgroup atomically, before the child can run.
	// A foreground exec gives us a waitable PID 1 without a second fork.
	cmd.SysProcAttr = &syscall.SysProcAttr{
		UseCgroupFD: true, CgroupFD: int(grp.Fd()),
		Cloneflags: syscall.CLONE_NEWPID | syscall.CLONE_NEWNET | syscall.CLONE_NEWIPC | syscall.CLONE_NEWUTS,
		Setpgid:    true,
	}
	return cmd
}

func (m *machine) boot(digest string) string {
	if _, code := image(digest, false); code != "" {
		return code
	}
	grp, err := group(m.id)
	if err != nil {
		return "cgroup"
	}
	defer grp.Close()
	dir := store + "/images/" + digest
	root := jails + m.id + "/root"
	if os.MkdirAll(root, 0700) != nil {
		return "disk"
	}
	if home(disks+m.id, dir+"/home.ext4", m.generation, m.uid) != nil {
		return "disk"
	}
	for _, file := range []string{"kernel", "rootfs.ext4"} {
		if os.Link(dir+"/"+file, root+"/"+file) != nil {
			return "disk"
		}
	}
	if os.Link(disks+m.id, root+"/home.ext4") != nil || os.WriteFile(root+"/config.json", []byte(config), 0444) != nil {
		return "disk"
	}
	cmd := jailer(dir, m.id, m.uid, grp)
	if err := cmd.Start(); err != nil {
		return "config"
	}
	m.cmd = cmd
	return ""
}
