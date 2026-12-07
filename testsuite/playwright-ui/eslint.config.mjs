// Copyright (C) 2026 Storj Labs, Inc.
// See LICENSE for copying information.

import js from '@eslint/js';
import tsPlugin from '@typescript-eslint/eslint-plugin';
import tsParser from '@typescript-eslint/parser';

export default [
    {
        ignores: ['node_modules/', 'test-results/', 'playwright-report/', 'allure-results/', 'allure-report/'],
    },
    js.configs.recommended,
    ...tsPlugin.configs['flat/recommended'],
    {
        files: ['**/*.ts'],
        languageOptions: {
            parser: tsParser,
        },
        rules: {
            'no-tabs': 'warn',
            'indent': ['warn', 4, { 'SwitchCase': 0 }],
            'no-multiple-empty-lines': ['error', { 'max': 1 }],
            '@typescript-eslint/no-unused-vars': 'off',
            '@typescript-eslint/no-empty-function': 'off',
            '@typescript-eslint/no-require-imports': 'off',
            'object-curly-spacing': ['error', 'always'],
            'quotes': ['error', 'single', { 'allowTemplateLiterals': true }],
            'semi': ['error', 'always'],
            'keyword-spacing': ['error'],
            'comma-dangle': ['error', 'always-multiline'],
            'no-trailing-spaces': ['error'],
            'eqeqeq': ['error'],
            'comma-spacing': ['error'],
            'arrow-spacing': ['error'],
            'space-in-parens': ['error'],
            'space-before-blocks': ['error'],
        },
    },
];
