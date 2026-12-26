const { test, expect } = require('@playwright/test');

test('a browser opens a page and runs its script', async ({ page }) => {
  await page.goto('/');
  await page.getByRole('button').click();
  await expect(page.getByRole('button')).toHaveText('clicked');
});
