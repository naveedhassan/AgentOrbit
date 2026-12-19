package internal

import (
	"log"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/robfig/cron/v3"
)

type Scheduler struct {
	mu       sync.Mutex // Reload runs from template hooks, possibly concurrently
	cron     *cron.Cron
	orch     *Orchestrator
	registry *TemplateRegistry
}

func NewScheduler(orch *Orchestrator, registry *TemplateRegistry) *Scheduler {
	return &Scheduler{
		orch:     orch,
		registry: registry,
	}
}

func (s *Scheduler) Start() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.start()
}

func (s *Scheduler) start() {
	if s.cron != nil {
		s.cron.Stop()
	}
	s.cron = cron.New(cron.WithLocation(time.UTC))
	s.registerJobs()
	s.cron.Start()
}

func (s *Scheduler) Stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cron != nil {
		s.cron.Stop()
	}
}

func (s *Scheduler) Reload() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cron != nil {
		s.cron.Stop()
	}
	s.start()
}

func (s *Scheduler) registerJobs() {
	for _, tmpl := range s.registry.List() {
		if tmpl.CronExpr == "" {
			continue
		}
		tmpl := tmpl
		expr := tmpl.CronExpr
		if tmpl.CronTimezone != "" {
			expr = "CRON_TZ=" + tmpl.CronTimezone + " " + expr
		}
		entryID, err := s.cron.AddFunc(expr, func() {
			s.executeCronJob(tmpl)
		})
		if err != nil {
			log.Printf("cron: failed to register %s expr %q: %v", tmpl.ID, expr, err)
			continue
		}
		log.Printf("cron: registered %s entry=%d expr=%q", tmpl.ID, entryID, expr)
	}
}

func (s *Scheduler) executeCronJob(tmpl *AgentTemplate) {
	ex := &Execution{
		ID:            uuid.New().String(),
		EventID:       uuid.New().String(),
		TriggerType:   "cron",
		TriggerSource: tmpl.ID,
		TemplateID:    tmpl.ID,
		State:         StateReceived,
		Attempt:       1,
		MaxAttempts:   3,
		Params:        tmpl.CronParams,
		CreatedAt:     now(),
		UpdatedAt:     now(),
	}
	if err := s.orch.SubmitExecution(ex); err != nil {
		log.Printf("cron: submit execution for %s: %v", tmpl.ID, err)
	}
}
