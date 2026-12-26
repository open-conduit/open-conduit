package inproc

// CodeRestartRequired is the code, for Report and for doctor, of an entry
// whose config changed in a way its extension takes only when it registers the
// entry: it runs on without the change until the daemon restarts.
const CodeRestartRequired = "restart_required"

// RestartRequired is doctor's note on such an entry, by its registration name
// ("<type>/<scope>/<entry>").
func RestartRequired(entry string) string {
	return CodeRestartRequired + ": the running entry " + entry + " doesn't have all of its current config; restart the daemon to apply it"
}
