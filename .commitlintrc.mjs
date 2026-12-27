export default {
  extends: ['@commitlint/config-conventional'],
  rules: {
    'body-max-line-length': [0],
    'footer-max-line-length': [0],
  },
  // Dependabot starts its summary with a capital or not by guessing at the
  // style of our recent commits, and dependabot.yml has no setting for it. A
  // "Co-Authored-By: Claude" line is enough for it to guess a capital. The type
  // and scope, which are what the release reads, are dependabot.yml's.
  ignores: [(message) => /^chore\(deps\): (Bump|Update) /.test(message)],
};
