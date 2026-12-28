// Corral runs large language models locally: a model store, a scheduler over
// llama.cpp, Ollama/OpenAI/Anthropic compatible APIs, a web UI and a CLI.
package main

import (
	"os"

	"github.com/kstrlai/agent/internal/cli"
)

func main() { os.Exit(cli.Main(os.Args[1:])) }
