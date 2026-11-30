-- Migration: optional checklist steps on habits (drserver#126)
--
-- habit_steps holds each habit's ordered checklist. habit_step_checks holds
-- check state per occurrence date (same meaning as habit_completions.date), so
-- the checklist resets on every occurrence. A habit_completions row is only
-- written once every step is checked; partial checks never create one.

-- =============================================================================
-- HABIT STEPS
-- =============================================================================

create table public.habit_steps (
  step_id    uuid primary key default gen_random_uuid(),
  habit_id   uuid not null references public.habits(habit_id) on delete cascade,
  title      text not null check (char_length(title) between 1 and 200),
  position   integer not null,            -- 0-based display order
  created_at timestamptz not null default now(),
  updated_at timestamptz not null default now()
);
create index habit_steps_habit_id_idx on public.habit_steps (habit_id);

-- =============================================================================
-- HABIT STEP CHECKS
-- =============================================================================

create table public.habit_step_checks (
  habit_id   uuid not null references public.habits(habit_id) on delete cascade,
  step_id    uuid not null references public.habit_steps(step_id) on delete cascade,
  user_id    uuid not null,
  date       date not null,               -- same meaning as habit_completions.date
  checked_at timestamptz not null default now(),
  primary key (step_id, date)
);
create index habit_step_checks_habit_date_idx on public.habit_step_checks (habit_id, date);

-- =============================================================================
-- GRANTS (match habits / habit_completions)
-- =============================================================================

grant delete, insert, references, select, trigger, truncate, update on table public.habit_steps to anon;
grant delete, insert, references, select, trigger, truncate, update on table public.habit_steps to authenticated;
grant delete, insert, references, select, trigger, truncate, update on table public.habit_steps to service_role;

grant delete, insert, references, select, trigger, truncate, update on table public.habit_step_checks to anon;
grant delete, insert, references, select, trigger, truncate, update on table public.habit_step_checks to authenticated;
grant delete, insert, references, select, trigger, truncate, update on table public.habit_step_checks to service_role;

-- =============================================================================
-- ROW LEVEL SECURITY
-- =============================================================================

alter table public.habit_steps enable row level security;
alter table public.habit_step_checks enable row level security;

-- habit_steps has no user_id column: ownership comes from the parent habit.
create policy "Users can view their own habit steps"
on public.habit_steps for select
using (exists (select 1 from public.habits h where h.habit_id = habit_steps.habit_id and h.user_id = auth.uid()));

create policy "Anchors can view steps of habits they anchor"
on public.habit_steps for select
using (exists (select 1 from public.habits h where h.habit_id = habit_steps.habit_id and h.anchor_id = auth.uid()));

create policy "Users can create their own habit steps"
on public.habit_steps for insert
with check (exists (select 1 from public.habits h where h.habit_id = habit_steps.habit_id and h.user_id = auth.uid()));

create policy "Users can update their own habit steps"
on public.habit_steps for update
using (exists (select 1 from public.habits h where h.habit_id = habit_steps.habit_id and h.user_id = auth.uid()))
with check (exists (select 1 from public.habits h where h.habit_id = habit_steps.habit_id and h.user_id = auth.uid()));

create policy "Users can delete their own habit steps"
on public.habit_steps for delete
using (exists (select 1 from public.habits h where h.habit_id = habit_steps.habit_id and h.user_id = auth.uid()));

create policy "Users can view their own habit step checks"
on public.habit_step_checks for select
using (auth.uid() = user_id);

create policy "Users can create their own habit step checks"
on public.habit_step_checks for insert
with check (auth.uid() = user_id);

create policy "Users can update their own habit step checks"
on public.habit_step_checks for update
using (auth.uid() = user_id)
with check (auth.uid() = user_id);

create policy "Users can delete their own habit step checks"
on public.habit_step_checks for delete
using (auth.uid() = user_id);

comment on table public.habit_steps is 'Optional ordered checklist steps on a habit';
comment on table public.habit_step_checks is 'Per-occurrence (date) check state of habit steps; a habit completes only when every step is checked';
