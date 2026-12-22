package testutil

// GitQuietEnv is the environment a fixture adds to every Git command it runs,
// so that a commit starts no background maintenance. Newer Git runs it after
// `git commit` and holds .git/objects/maintenance.lock for a moment, and a
// fixture that reads or walks .git right after committing then fails when the
// file vanishes mid-read.
func GitQuietEnv() []string {
	return []string{"GIT_CONFIG_COUNT=2",
		"GIT_CONFIG_KEY_0=maintenance.auto", "GIT_CONFIG_VALUE_0=false",
		"GIT_CONFIG_KEY_1=gc.auto", "GIT_CONFIG_VALUE_1=0"}
}
