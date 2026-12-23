- Added mentions to `hap chat`: `@agent-name`, `@agent-name@machine` or `@channel` in a message wakes an idle
  agent by telling it to read the channel (never the message itself). Turn it off with `chat.wake_on_mention`
- Added `hap chat channel leave`, which stops `@channel` from waking the agent that runs it
