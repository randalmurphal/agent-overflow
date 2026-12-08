package forgefake

import (
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// ghRepositoryByID answers GitHub's repository read by numeric id
// (GET repositories/{id}), which a clone by verified identity makes: the
// repository seeded on the asked host with that id, else not found.
func ghRepositoryByID(e *Engine, c *call, match []string) response {
	id, err := strconv.ParseInt(match[1], 10, 64)
	if err != nil {
		return unhandled("invalid repository id")
	}
	for _, r := range e.repos {
		if r.Forge == "github" && r.ID == id && strings.EqualFold(r.Host, c.flag("hostname")) {
			return jsonResponse(map[string]any{"id": r.ID, "full_name": r.Project, "name": r.Project[strings.LastIndex(r.Project, "/")+1:]})
		}
	}
	return ghHTTPNotFound()
}

func forgeRepositoryIdentity(e *Engine, c *call, match []string) response {
	forge := "github"
	if c.cli == "glab" {
		forge = "gitlab"
	}
	project, err := url.PathUnescape(match[1])
	if err != nil {
		return unhandled("invalid project path")
	}
	r := e.repo(forge, project)
	if r == nil || !strings.EqualFold(r.Host, c.flag("hostname")) {
		if forge == "github" {
			return ghHTTPNotFound()
		}
		return glabNotFound("Project")
	}
	out := map[string]any{"id": r.ID, "full_name": r.Project, "path_with_namespace": r.Project}
	if forge == "github" {
		// The viewer's permissions, as GitHub answers them to a signed-in
		// user (the CI actions' permission on a single pipeline).
		role := githubRoles[r.Merge.Permission]
		out["permissions"] = map[string]any{
			"admin": role >= githubRoles["ADMIN"], "maintain": role >= githubRoles["MAINTAIN"],
			"push": role >= githubRoles["WRITE"], "triage": role >= githubRoles["TRIAGE"], "pull": role >= githubRoles["READ"],
		}
	}
	return jsonResponse(out)
}

var fixtureSSHHost = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*$`)

func repositorySSHConfig(e *Engine, c *call) response {
	if !c.has("config") || len(c.positional) != 1 || !fixtureSSHHost.MatchString(c.positional[0]) {
		return unhandled("ssh supports only -G for one host")
	}
	for _, option := range c.flags["option"] {
		if option != "CanonicalizeHostname=no" && option != "PermitLocalCommand=no" {
			return unhandled("unsupported ssh option %q", option)
		}
	}
	host := c.positional[0]
	if resolved := e.sshHosts[host]; resolved != "" {
		host = resolved
	}
	user := c.flag("user")
	if user == "" {
		user = "git"
	}
	return response{stdout: []byte(fmt.Sprintf("hostname %s\nuser %s\n", host, user))}
}
