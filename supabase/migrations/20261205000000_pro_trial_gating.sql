-- Pro gating for the 14-day trial (drserver#130, drmobile#221).
--
-- 1. roadmaps.legacy_free: any roadmap already started or anchored when this
--    release ships finishes under the old free rules (including its Anchor).
--    AI roadmaps generated but not yet started stay false and need Pro at
--    "Start Roadmap". Nothing in the app sets this to true afterwards;
--    RestartRoadmap clears it.
ALTER TABLE public.roadmaps
  ADD COLUMN IF NOT EXISTS legacy_free boolean NOT NULL DEFAULT false;

UPDATE public.roadmaps
   SET legacy_free = true
 WHERE start_date IS NOT NULL
    OR anchor_id IS NOT NULL;

-- 2. entitlements.trial_reminder_sent_at: set when the "trial ends in 2 days"
--    push is sent so it goes out once per trial. Cleared when a new trial
--    starts.
ALTER TABLE public.entitlements
  ADD COLUMN IF NOT EXISTS trial_reminder_sent_at timestamptz NULL;

-- Partial index for the hourly reminder scan: only trialing rows that have
-- not been reminded yet are ever candidates.
CREATE INDEX IF NOT EXISTS entitlements_trial_reminder_due_idx
  ON public.entitlements (trial_ends_at)
  WHERE status = 'trialing' AND trial_reminder_sent_at IS NULL;
