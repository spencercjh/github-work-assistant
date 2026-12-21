package app

import "encoding/json"

// A batch review attests to one manifest. Keeping it outside the shared rule
// lets the operator review a successor without changing its parent's guide.
type batchSkipApproval struct {
	ForkID string `json:"fork_id"`
	Round  string `json:"round"`
	Guide  string `json:"guide_version"`
	Head   string `json:"head"`
	Tree   string `json:"tree"`
	ForkSkipApproval
}

func (c Config) batchApproval(f ForkSpec, round string, source Workspace, mapping string) *batchSkipApproval {
	if f.Queue == nil || f.Validation == nil || c.configDir == "" || !idRE.MatchString(round) {
		return nil
	}
	data, err := ReadPrivateFile(c.PrivateFile("skip-approval-" + round + ".json"))
	var a batchSkipApproval
	if err != nil || json.Unmarshal(data, &a) != nil || a.ForkID != f.ID || a.Round != round ||
		a.Guide != source.GuideVersion || !idRE.MatchString(a.Guide) || a.Head != source.Head ||
		!shaRE.MatchString(a.Head) || !shaRE.MatchString(a.Tree) || a.Target != source.Base || a.Mapping != mapping {
		return nil
	}
	policy := *f.Validation
	policy.SkipApprovals = []ForkSkipApproval{a.ForkSkipApproval}
	if policy.validate() != nil {
		return nil
	}
	return &a
}
