import nextVitals from 'eslint-config-next/core-web-vitals';
const config = [
  ...nextVitals,
  { ignores: ['out/**', '.next/**', 'next-env.d.ts'] },
  {
    rules: {
      'react-hooks/set-state-in-effect': 'off',
      'react-hooks/refs': 'off',
    },
  },
];

export default config;
