class Store:
    def load(self, name: str) -> str:
        return name


def load_order(name: str) -> str:
    return Store().load(name)
