package controller

type pair struct {
	Profile string `json:"profile"`
	Policy  string `json:"policy"`
}

func parsePair(args []string) (pair, error) {
	var selected pair
	for len(args) > 0 {
		arg := args[0]
		args = args[1:]
		field := &selected.Profile
		switch arg {
		case "-p", "--policy":
			field = &selected.Policy
			fallthrough
		case "-o", "--outbound":
			if len(args) == 0 {
				return pair{}, ErrUsage
			}
			arg, args = args[0], args[1:]
		}
		if *field != "" || !namePattern.MatchString(arg) {
			return pair{}, ErrUsage
		}
		*field = arg
	}
	return selected, nil
}

func (p pair) withDefaults(previous pair) pair {
	if p.Profile == "" {
		p.Profile = previous.Profile
	}
	if p.Policy == "" {
		p.Policy = previous.Policy
	}
	return p
}

func (c *controller) resolvePair(selected pair) (pair, error) {
	saved, err := readPreferences(c.root)
	if err != nil {
		return pair{}, err
	}
	selected = selected.withDefaults(saved.pair)
	if !namePattern.MatchString(selected.Profile) || c.configRoot != "" && !namePattern.MatchString(selected.Policy) {
		return pair{}, ErrUsage
	}
	return selected, nil
}
