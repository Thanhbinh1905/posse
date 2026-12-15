package app

import "strings"

// fakeGraphQLFromViews is a shell command that prints the PR watch's GraphQL
// answer from `gh pr view` JSON files, given as shell words: each
// pullRequest alias in the query gets the view whose URL ends in its number.
// The query is the last argument of `gh api graphql`.
func fakeGraphQLFromViews(views ...string) string {
	return `python3 -c 'import json,re,sys
views={}
for path in sys.argv[2:]:
    try: view=json.load(open(path))
    except Exception: continue
    views[view["url"].rsplit("/",1)[1]]=view
pulls={}
for alias,number in re.findall(r"(pr\d+): pullRequest\(number: (\d+)\)",sys.argv[1]):
    if number not in views: continue
    pull=dict(views[number]); checks=pull.get("statusCheckRollup") or []; state="SUCCESS"
    for check in checks:
        conclusion=(check.get("conclusion") or "").upper(); context=(check.get("state") or "").upper(); status=(check.get("status") or "COMPLETED").upper()
        if conclusion in ("FAILURE","TIMED_OUT","ACTION_REQUIRED","STARTUP_FAILURE") or context in ("ERROR","FAILURE"): state="FAILURE"; break
        if status!="COMPLETED" or context in ("PENDING","EXPECTED"): state="PENDING"
    pull["statusCheckRollup"]={"state":state,"contexts":{"nodes":checks}}
    pulls[alias]=pull
print(json.dumps({"data":{"repo1":pulls}}))' "$(eval printf %s \"\${$#}\")" ` + strings.Join(views, " ")
}
