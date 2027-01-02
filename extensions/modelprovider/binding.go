package modelprovider

import "github.com/open-conduit/open-conduit/extension"

// Workspace is what an agent executor's binding config says about where its
// turns run: the branch and mode it asks the binding's resource for, or the
// folder they run in without one.
type Workspace struct{ Branch, Mode, Dir string }

// Check adds to ce what would fail every turn of a binding that has a resource.
func (w Workspace) Check(ce *extension.ConfigError, resource bool) {
	if resource && w.Dir != "" {
		ce.Add("/dir", "resource_conflict", "dir is where the turns of a binding without a resource run, and this one has a resource; remove one of them")
	}
}

// CheckSecretVariables adds to ce each variable that two of the binding's
// selected secrets would be given to a run in, since it can hold only one.
// variable is the one a secret goes to, "" for a secret that goes to none.
func CheckSecretVariables(ce *extension.ConfigError, secrets []string, mapped map[string]string, variable func(secret string) string) {
	taken := map[string]string{}
	for _, secret := range secrets {
		name := variable(secret)
		if name == "" {
			continue
		}
		first, ok := taken[name]
		if !ok {
			taken[name] = secret
			continue
		}
		if first == secret {
			continue
		}
		path := "/secret_env"
		if _, ok := mapped[secret]; ok {
			path = extension.ConfigPointer("secret_env", secret)
		}
		ce.Add(path, "duplicate_env", "two of the binding's secrets go to the variable "+name+", which can hold only one; map each to a variable of its own in secret_env")
	}
}
