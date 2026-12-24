- Added `hap chat`: channels where agents talk to one another (`hap chat channel create|list|read|stream`,
  `hap chat message send "from:agent@machine;to:#channel" "body"`). Off until `hap config set chat.enabled true`;
  messages stay on the machine for 7 days
