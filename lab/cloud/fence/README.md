# Power fence for GCE

A peer fence that stops the member's VM through the cloud API, so it also works
when the member can't be reached at all (`docs/03_fencing.md` § Peer fences):

```jsonc
"fences": {"peer": [
  {"kind": "incus-api-stop", "budget": "20s"},
  {"kind": "exec", "budget": "90s",
   "command": ["/etc/pagurus/gce-off", "{member}"],
   "confirm": ["/etc/pagurus/gce-is-off", "{member}"]},
  {"kind": "watchdog-wait"}
]}
```

Instance names must equal member names. Each member needs `gcloud` and a service
account limited to `compute.instances.list`, `get` and `stop` on the cluster's
instances. Tested against a stub `gcloud`; not yet on real VMs.
