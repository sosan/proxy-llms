package rtk

// Registry maps filter names to their implementations (mirrors REGISTRY in
// src/transformers/rtk/registry.ts).
var Registry = map[string]*Filter{
	FilterGitDiff:       {Name: FilterGitDiff, Fn: GitDiff},
	FilterGitStatus:     {Name: FilterGitStatus, Fn: GitStatus},
	FilterGrep:          {Name: FilterGrep, Fn: Grep},
	FilterFind:          {Name: FilterFind, Fn: Find},
	FilterDedupLog:      {Name: FilterDedupLog, Fn: DedupLog},
	FilterLS:            {Name: FilterLS, Fn: Ls},
	FilterTree:          {Name: FilterTree, Fn: Tree},
	FilterSmartTruncate: {Name: FilterSmartTruncate, Fn: SmartTruncate},
	FilterReadNumbered:  {Name: FilterReadNumbered, Fn: ReadNumbered},
	FilterSearchList:    {Name: FilterSearchList, Fn: SearchList},
}

// aliases mirrors Rust resolve_filter: rg → grep, fd → find.
var aliases = map[string]*Filter{
	"rg": Registry[FilterGrep],
	"fd": Registry[FilterFind],
}

// ResolveFilter looks up a filter by name, including the rg/fd aliases.
func ResolveFilter(name string) *Filter {
	if filter := Registry[name]; filter != nil {
		return filter
	}
	return aliases[name]
}

// AllFilters returns the registered filters keyed by name.
func AllFilters() map[string]*Filter { return Registry }
