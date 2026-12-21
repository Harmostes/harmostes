package main

import (
	"fmt"

	"example.com/goapp/internal/store"
)

func main() {
	fmt.Println(store.Load("orders"))
}
