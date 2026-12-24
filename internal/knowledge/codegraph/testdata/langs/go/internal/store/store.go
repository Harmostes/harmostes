package store

type Repo struct {
	Name string
}

func Load(name string) Repo {
	return Repo{Name: name}
}
