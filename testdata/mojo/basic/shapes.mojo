struct Box:
    var value: Int

    def __init__(out self, value: Int):
        self.value = value

    def read(self) -> Int:
        return self.value


def nested() -> Int:
    def local() -> Int:
        return 2
    return local()
