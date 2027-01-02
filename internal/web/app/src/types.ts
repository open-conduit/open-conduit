// The data the server sends each page: the JSON of view.go and viewwork.go.
// Times and durations are in milliseconds; a time of 0 is none.

export interface View {
  csrf: string;
  back: string;
  now: number;
  title: string;
  needs_you: number;
  /** Whoever reads this can't run commands on the daemon's machine. */
  no_shell?: boolean;
  error?: string;
  /** The status bar now, on a refresh. */
  status?: Status;
  /** The daemon gave nothing to draw, only the error. */
  unread?: boolean;
  list?: List;
  needs?: Needs;
  work?: Detail;
  missing?: { id: string; not_found: boolean };
}

export interface Status {
  ready: boolean;
  daemon: string;
  generation: string;
  slots?: { pool: string; in_use: number; rest: string }[];
}

export interface Life {
  start: number;
  end: number;
  ran: number;
  spans: Span[];
}
export interface Span {
  turn: number;
  segment: number;
  a: number;
  b: number;
  tone: string;
}

export interface MenuItem {
  label: string;
  href?: string;
  note?: string;
  destructive?: boolean;
  extension?: boolean;
}

export interface Row {
  /** Changes whenever an agent has run again. */
  asked?: string;
  id: string;
  title: string;
  ref: string;
  /** The scope's ID, for links; scope_name is what to call it. */
  scope: string;
  scope_name: string;
  requester?: string;
  group: string;
  kind: string;
  label: string;
  line: string;
  since: number;
  life: Life;
  menu: MenuItem[];
  primary?: MenuItem;
  holdable?: boolean;
  held?: boolean;
}

export interface Tab {
  label: string;
  href: string;
  n: number;
  on?: boolean;
  /** n isn't known: the Work it counts couldn't be read. */
  unread?: boolean;
}
export interface Filter {
  label: string;
  name: string;
  any?: string;
  value?: string;
  opts: { v: string; label: string; on?: boolean }[];
}
export interface List {
  tabs: Tab[];
  waiting?: Tab[];
  query: string;
  filters: Filter[];
  tokens?: { label: string; href: string }[];
  clear: string;
  all: string;
  groups: { key: string; label: string; n: number; rows: Row[] }[];
  open_for: number;
  ran: number;
  more?: string;
  shown: number;
  closed: number;
  empty?: string;
  /** The Work that couldn't be read, which faceted and closed leave out:
   * open, finished or all. */
  unread?: string;
  faceted: number;
  state: string;
  start: boolean;
}

export interface Action {
  provider: string;
  id: string;
  label: string;
  prompt?: string;
  choices?: string[];
  awaited?: boolean;
  secret?: string;
}
export interface Section {
  title?: string;
  text?: string;
  fields?: { name: string; value: string }[];
  table?: { columns: string[]; rows: string[][] };
  links?: Link[];
  actions?: Action[];
}
export interface Panel {
  provider: string;
  id: string;
  title: string;
  sections: Section[];
}
export interface Link {
  label: string;
  url: string;
}
export interface Failure {
  summary: string;
  detail?: string;
  remedy?: string;
}

export interface Needs {
  /** Open Work couldn't all be read, so more may be blocked than is listed. */
  unread?: boolean;
  /** The Work list's tabs, when this page is one of them. */
  tabs?: Tab[];
  /** Offers Start Work, as the list does, when it is one of its tabs. */
  start?: boolean;
  decisions: (Row & { panels: Panel[]; extra: Action[] })[];
  /** The last turn asked something of a person. */
  asks: (Row & { dismiss?: MenuItem })[];
  repairs: (Row & { failure?: Failure; history: string })[];
  held: (Row & { reason: string; release: string })[];
  watch: Row[];
  receipts: {
    at: number;
    summary: string;
    call: string;
    event?: string;
    work?: string;
    href?: string;
  }[];
}

export interface Stretch {
  turn: number;
  segment: number;
  woke: string;
  type?: string;
  a: number;
  b: number;
  tone: string;
  summary?: string;
  then?: string;
  failure?: Failure;
  report?: string;
  /** What it handed back to whoever asked for the Work. */
  result?: string;
  /** It never started, for want of a runner. */
  refused?: boolean;
  /** What became of a run that failed or was refused. */
  followed?: string;
}
/** One entry of a Work's conversation; body is HTML the server escaped. */
export interface StoryItem {
  kind: "said" | "note" | "run" | "wait";
  at: number;
  event?: string;
  type?: string;
  speaker?: "person" | "work" | "other";
  who?: string;
  text: string;
  body?: string;
  links?: Link[];
  turn?: number;
  segment?: number;
}
export interface Turn {
  n: number;
  id: string;
  state: string;
  binding?: string;
  executor?: string;
  workspace?: string;
  cost?: string;
  tokens?: string;
  deadline?: number;
  /** The agent has yet to start, or to start again after a wait. */
  starting?: boolean;
  /** What is being done before it can, in the words of what does it. */
  doing?: string;
  launches?: {
    label: string;
    took: number;
    phases: {
      name: string;
      inside?: boolean;
      took: number;
      running?: boolean;
      outcome?: string;
    }[];
  }[];
}
export interface Event {
  id: string;
  sequence: string;
  type: string;
  woke: string;
  source: string;
  actor?: string;
  at: number;
  received_at: number;
  effect: string;
  turn?: number;
  /** Who had what it carried erased, and when. */
  erased?: string;
  route?: {
    route?: string;
    binding?: string;
    generation?: string;
    policy?: string;
    reason?: string;
    disposition?: string;
    handler_reason?: string;
    display_refused?: string;
    error?: string;
    attempts?: number;
    refusals?: { route: string; reason?: string }[];
  };
  skip?: boolean;
  reroute?: boolean;
}
/** A stage of a Work, or something one opened with the Work on it. */
export interface FlowBox {
  id: string;
  /** It is of the Work whose page this is. */
  here?: boolean;
  /** It is in a project the reader may not open, or its words were erased. */
  hidden?: boolean;
  erased?: boolean;
  stage: number;
  /** The project's name, when the flow is in more than one. */
  scope?: string;
  ref?: string;
  title?: string;
  links?: Link[];
  works?: string[];
  asked_by?: string;
  /** No agent is on it, and one waited for it. */
  for_person?: boolean;
  /** What woke the Work into this stage. */
  after?: { kind: string; text?: string }[];
  state: string;
  detail?: string;
  /** What happened to the item: "approved", "merged". */
  words?: string[];
  start?: number;
  end?: number;
}

/** What a Work is part of. The boxes are in an order that every link follows. */
export interface Flow {
  boxes: FlowBox[];
  links: { from: string; to: string; kind: string; for?: string }[];
  /** How many more things there are than boxes, at least. */
  left_out?: number;
}

export interface Detail extends Row {
  /** Absent when the Work is the whole of its flow. */
  flow?: Flow;
  state: string;
  revision: string;
  work_kind: string;
  created: number;
  keys: string[];
  links: Link[];
  summary?: string;
  wait?: { said?: string; types?: string[]; due?: number };
  /** What starts the next run, when the last ended without a wait. */
  idle?: string;
  /** What the last turn left a person to do. */
  ask?: {
    /** What it asked for, in words that follow "needs". */
    for: string;
    text?: string;
    body?: string;
    at?: number;
    links?: Link[];
    dismiss: MenuItem;
  };
  hold?: {
    reason?: string;
    at: number;
    /** It is tried again by itself, and a release only tries it sooner. */
    retried?: boolean;
    /** When a usage limit's provider said that it lifts, if it did. */
    resets?: number;
    /** When Work held for an outage or for capacity is next tried. */
    next?: number;
    /** What Work held for capacity waits for, in place of reason. */
    waits?: string;
    /** What the provider that had no room said of why. */
    detail?: string;
    /** When it said that ends. */
    ends?: number;
    /** How it starts by itself, where reason doesn't say. */
    starts?: string;
    account?: string;
    /** Bindings on another account it could go on with now. */
    carry_on?: MenuItem[];
  };
  repair?: {
    label: string;
    text: string;
    failure?: Failure;
    policy?: string;
    hold: string;
  };
  acting: Panel[];
  panels: Panel[];
  extra: Action[];
  request: {
    who?: string;
    at?: number;
    text?: string;
    body?: string;
    more?: number;
  };
  came: {
    at?: number;
    text?: string;
    body?: string;
    /** The run's own line about body, when that is its result. */
    summary?: string;
    since?: string;
    failed?: boolean;
    links?: Link[];
  };
  story: StoryItem[];
  message?: { note: string };
  runs: Stretch[];
  dropped?: number;
  turns: Turn[];
  events: Event[];
  related: Row[];
  facts: {
    scope_name: string;
    route?: string;
    handler?: string;
    policy?: string;
    policy_text?: string;
    generation?: string;
    binding?: string;
    executor?: string;
    cost?: string;
    reported: number;
  };
}

export interface Activity {
  html: string;
  live: boolean;
  model?: string;
  calls: number;
  tools: number;
  errors: number;
  filters: { id: string; label: string; n: number }[];
}
