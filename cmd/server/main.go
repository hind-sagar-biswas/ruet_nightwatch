package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"ruet_nightwatch/internal/compiler"
	"ruet_nightwatch/internal/engine"
	"ruet_nightwatch/internal/llm"
	"ruet_nightwatch/internal/server"
	"ruet_nightwatch/internal/session"
)

func main() {
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	llmClient := llm.NewClientFromEnv()
	var caller compiler.LLMCaller
	if llmClient.Configured() {
		caller = llmClient
	}
	ruleCompiler := compiler.NewCompiler(caller)
	eng := engine.New(engine.CompilerAdapter{Compiler: ruleCompiler})
	mgr := session.NewManager(eng.ProcessEvent)
	srv := server.NewHTTPServer(":"+port, server.NewHandler(llmClient, mgr))

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	go func() {
		log.Printf("nightwatch listening on :%s (gemini_configured=%v, model=%s)", port, llmClient.Configured(), llmClient.Model())
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("server error: %v", err)
		}
	}()

	<-ctx.Done()
	log.Println("shutting down server...")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("graceful shutdown error: %v", err)
	}
}
